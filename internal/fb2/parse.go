// Package fb2 parses FB2 (FictionBook) metadata.
//
// The parser reads only up to the end of <description> and stops: the body
// and the base64 <binary> payloads are never touched. This is what makes
// scanning tens of thousands of files cheap (see docs/scanning.md).
package fb2

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"html"
	"io"
	"os"
	"regexp"
	"strings"

	"golang.org/x/text/encoding/htmlindex"
	"golang.org/x/text/encoding/unicode"
)

var (
	// ErrNoDescription means the document has no <description> before
	// <body>/<binary>, or the description never appeared at all.
	ErrNoDescription = errors.New("fb2: description not found")
)

// Author is a single FB2 author record.
type Author struct {
	First  string `xml:"first-name"`
	Middle string `xml:"middle-name"`
	Last   string `xml:"last-name"`
	Nick   string `xml:"nickname"`
}

// Display returns "First Middle Last", falling back to the nickname.
func (a Author) Display() string {
	name := strings.Join(strings.Fields(strings.Join([]string{a.First, a.Middle, a.Last}, " ")), " ")
	if name == "" {
		return strings.TrimSpace(a.Nick)
	}
	return name
}

// SortName returns "Last, First" for alphabetical indexes.
func (a Author) SortName() string {
	last := strings.TrimSpace(a.Last)
	first := strings.TrimSpace(a.First)
	switch {
	case last != "" && first != "":
		return last + ", " + first
	case last != "":
		return last
	default:
		return a.Display()
	}
}

// Sequence is a book series (<sequence name="..." number="..."/>).
type Sequence struct {
	Name   string `xml:"name,attr"`
	Number string `xml:"number,attr"`
}

// Description is the useful part of an FB2 file.
type Description struct {
	Title          string
	Lang           string
	Year           string
	Publisher      string
	ISBN           string
	DocumentID     string
	DocumentDate   string
	CoverID        string // <binary id="..."> holding the cover, without '#'
	Annotation     string // sanitized inline HTML: p, emphasis, strong, sub, sup, br
	AnnotationText string // plain text of the annotation, for FTS and previews
	Genres         []string
	Authors        []Author
	Sequences      []Sequence
}

// Sequence returns the first sequence, if any.
func (d *Description) Sequence() (Sequence, bool) {
	if len(d.Sequences) == 0 {
		return Sequence{}, false
	}
	return d.Sequences[0], true
}

// annotationXML keeps the inner markup: a plain string field would silently
// drop everything as soon as the annotation contains <p> elements.
type annotationXML struct {
	Inner string `xml:",innerxml"`
}

type titleInfo struct {
	Genres     []string      `xml:"genre"`
	Authors    []Author      `xml:"author"`
	BookTitle  string        `xml:"book-title"`
	Annotation annotationXML `xml:"annotation"`
	Lang       string        `xml:"lang"`
	Sequences  []Sequence    `xml:"sequence"`
	Coverpage  struct {
		Image struct {
			Href string `xml:"href,attr"`
		} `xml:"image"`
	} `xml:"coverpage"`
}

type documentInfo struct {
	ID   string `xml:"id"`
	Date string `xml:"date"`
}

type publishInfo struct {
	BookName  string `xml:"book-name"`
	Publisher string `xml:"publisher"`
	Year      string `xml:"year"`
	ISBN      string `xml:"isbn"`
}

type descriptionXML struct {
	TitleInfo    titleInfo    `xml:"title-info"`
	DocumentInfo documentInfo `xml:"document-info"`
	PublishInfo  publishInfo  `xml:"publish-info"`
}

// ParseAs decodes the document text as charset, ignoring the encoding
// declaration. Used as a fallback for mislabeled windows-1251 files.
func ParseAs(r io.Reader, charset string) (*Description, error) {
	return parse(r, charset)
}

// Parse reads r until </description> and returns the metadata.
func Parse(r io.Reader) (*Description, error) {
	return parse(r, "")
}

func parse(r io.Reader, override string) (*Description, error) {
	r = stripBOM(r)
	if override != "" {
		r = retag(r, override)
	}

	dec := xml.NewDecoder(r)
	// Real-world FB2 files contain bare '&' and unclosed tags. A scanner
	// should read what it can instead of rejecting the book.
	dec.Strict = false
	dec.Entity = xml.HTMLEntity // &nbsp; appears in the wild without a DOCTYPE
	dec.CharsetReader = charsetReader

	for {
		tok, err := dec.Token()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil, ErrNoDescription
			}
			return nil, fmt.Errorf("fb2: %w", err)
		}

		se, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}

		switch se.Name.Local {
		case "description":
			var raw descriptionXML
			if err := dec.DecodeElement(&raw, &se); err != nil {
				return nil, fmt.Errorf("fb2: description: %w", err)
			}
			return convert(&raw), nil

		case "body", "binary":
			// The description always comes first in a valid FB2 file.
			return nil, ErrNoDescription
		}
	}
}

// ParseFile is Parse over a file path.
func ParseFile(path string) (*Description, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return Parse(f)
}

// ParseFileAs is ParseAs over a file path.
func ParseFileAs(path, charset string) (*Description, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return ParseAs(f, charset)
}

func convert(raw *descriptionXML) *Description {
	d := &Description{
		Title:        strings.TrimSpace(raw.TitleInfo.BookTitle),
		Lang:         strings.TrimSpace(raw.TitleInfo.Lang),
		Year:         NormalizeYear(raw.PublishInfo.Year),
		Publisher:    strings.TrimSpace(raw.PublishInfo.Publisher),
		ISBN:         strings.TrimSpace(raw.PublishInfo.ISBN),
		DocumentID:   strings.TrimSpace(raw.DocumentInfo.ID),
		DocumentDate: strings.TrimSpace(raw.DocumentInfo.Date),
		CoverID:      strings.TrimPrefix(strings.TrimSpace(raw.TitleInfo.Coverpage.Image.Href), "#"),
	}

	if d.Title == "" {
		d.Title = strings.TrimSpace(raw.PublishInfo.BookName)
	}

	for _, g := range raw.TitleInfo.Genres {
		if g = strings.TrimSpace(g); g != "" {
			d.Genres = append(d.Genres, g)
		}
	}

	for _, a := range raw.TitleInfo.Authors {
		if a.Display() != "" {
			d.Authors = append(d.Authors, a)
		}
	}

	for _, s := range raw.TitleInfo.Sequences {
		if strings.TrimSpace(s.Name) != "" {
			d.Sequences = append(d.Sequences, Sequence{
				Name:   strings.TrimSpace(s.Name),
				Number: strings.TrimSpace(s.Number),
			})
		}
	}

	d.Annotation, d.AnnotationText = cleanAnnotation(raw.TitleInfo.Annotation.Inner)
	return d
}

const maxAnnotation = 32 << 10

var tagRE = regexp.MustCompile(`<[^>]*>`)

// cleanAnnotation turns FB2 inline markup (p, emphasis, strong, sub, sup, br)
// into safe HTML. Everything else is dropped, attributes are stripped, text is
// escaped. If the fragment is not well-formed XML the tags are simply removed.
func cleanAnnotation(raw string) (safe, text string) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", ""
	}
	if len(raw) > maxAnnotation {
		raw = raw[:maxAnnotation]
	}

	allowed := map[string]string{
		"p":        "p",
		"emphasis": "em",
		"strong":   "strong",
		"sub":      "sub",
		"sup":      "sup",
		"cite":     "blockquote",
		"br":       "br",
	}

	var h, t bytes.Buffer
	dec := xml.NewDecoder(strings.NewReader("<annotation>" + raw + "</annotation>"))
	dec.Entity = xml.HTMLEntity

	var failed bool
	blockStart := false // suppress indentation right after <p>
	pendingSpace := false

	flushSpace := func() {
		if !pendingSpace {
			return
		}
		if b := h.Bytes(); len(b) > 0 && b[len(b)-1] != '\n' && b[len(b)-1] != ' ' {
			h.WriteByte(' ')
			t.WriteByte(' ')
		}
		pendingSpace = false
	}

	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			failed = true
			break
		}

		switch el := tok.(type) {
		case xml.StartElement:
			flushSpace()
			name, ok := allowed[el.Name.Local]
			if !ok {
				continue
			}
			if name == "br" {
				h.WriteString("<br>")
				continue
			}
			h.WriteString("<" + name + ">")
			blockStart = name == "p" || name == "blockquote"

		case xml.CharData:
			s := collapseSpace(string(el))
			if strings.TrimSpace(s) == "" {
				pendingSpace = true
				continue
			}
			flushSpace()
			if blockStart {
				s = strings.TrimLeft(s, " ")
			}
			if s == "" {
				continue
			}
			h.WriteString(html.EscapeString(s))
			t.WriteString(s)
			blockStart = false

		case xml.EndElement:
			flushSpace()
			name, ok := allowed[el.Name.Local]
			if !ok || name == "br" {
				continue
			}
			trimRight(&h)
			trimRight(&t)
			h.WriteString("</" + name + ">")
			if name == "p" || name == "blockquote" {
				h.WriteByte('\n')
				t.WriteByte('\n')
			}
		}
	}

	if failed || h.Len() == 0 {
		plain := html.UnescapeString(tagRE.ReplaceAllString(raw, " "))
		plain = collapseSpace(plain)
		return html.EscapeString(strings.TrimSpace(plain)), strings.TrimSpace(plain)
	}

	return strings.TrimSpace(h.String()), strings.TrimSpace(t.String())
}

// collapseSpace turns runs of ASCII whitespace into a single space. Non-breaking
// spaces are preserved: they are meaningful in Russian typography.
func collapseSpace(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	space := false
	for _, r := range s {
		switch r {
		case ' ', '\t', '\r', '\n':
			if !space {
				b.WriteByte(' ')
			}
			space = true
		default:
			b.WriteRune(r)
			space = false
		}
	}
	return b.String()
}

func trimRight(b *bytes.Buffer) {
	s := strings.TrimRight(b.String(), " ")
	if len(s) != b.Len() {
		b.Reset()
		b.WriteString(s)
	}
}

// ExtractBinary returns the decoded bytes and content type of <binary id="…">.
// It has to read the whole file (binaries live at the end), so it is only used
// on demand, never during a scan.
func ExtractBinary(r io.Reader, id string) ([]byte, string, error) {
	want := strings.TrimPrefix(strings.TrimSpace(id), "#")
	if want == "" {
		return nil, "", ErrNoBinary
	}

	dec := xml.NewDecoder(stripBOM(r))
	dec.Strict = false
	dec.CharsetReader = charsetReader
	dec.Entity = xml.HTMLEntity

	for {
		tok, err := dec.Token()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil, "", ErrNoBinary
			}
			return nil, "", fmt.Errorf("fb2: %w", err)
		}

		se, ok := tok.(xml.StartElement)
		if !ok || se.Name.Local != "binary" {
			continue
		}

		var found string
		for _, attr := range se.Attr {
			if attr.Name.Local == "id" {
				found = attr.Value
				break
			}
		}
		if found != want {
			if err := dec.Skip(); err != nil {
				return nil, "", fmt.Errorf("fb2: skip binary: %w", err)
			}
			continue
		}

		var bin binaryXML
		if err := dec.DecodeElement(&bin, &se); err != nil {
			return nil, "", fmt.Errorf("fb2: binary %q: %w", want, err)
		}
		data, err := decodeBase64(bin.Data)
		if err != nil {
			return nil, "", fmt.Errorf("fb2: binary %q: %w", want, err)
		}
		return data, strings.TrimSpace(bin.ContentType), nil
	}
}

// ExtractBinaryFile is ExtractBinary over a file path.
func ExtractBinaryFile(path, id string) ([]byte, string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, "", err
	}
	defer f.Close()
	return ExtractBinary(f, id)
}

type binaryXML struct {
	ContentType string `xml:"content-type,attr"`
	ID          string `xml:"id,attr"`
	Data        string `xml:",innerxml"`
}

func decodeBase64(s string) ([]byte, error) {
	clean := strings.Map(func(r rune) rune {
		switch r {
		case ' ', '\t', '\r', '\n':
			return -1
		}
		return r
	}, s)

	for _, enc := range []*base64.Encoding{
		base64.StdEncoding, base64.RawStdEncoding,
		base64.URLEncoding, base64.RawURLEncoding,
	} {
		if data, err := enc.DecodeString(clean); err == nil {
			return data, nil
		}
	}
	return nil, errors.New("invalid base64")
}

var ErrNoBinary = errors.New("fb2: binary not found")

// NormalizeYear extracts the first plausible 4-digit year from FB2 metadata
// ("2004", "2004-2005", "ок. 1910"). Impossible values become empty so the
// catalog does not sort by year 22011.
func NormalizeYear(s string) string {
	m := yearRE.FindStringSubmatch(s)
	if len(m) < 2 {
		return ""
	}
	return m[1]
}

var yearRE = regexp.MustCompile(`(?:^|[^0-9])(1[0-9]{3}|20[0-9]{2}|2100)(?:[^0-9]|$)`)

// stripBOM drops a byte order mark without buffering the whole file. UTF-16
// files are decoded on the fly: they are rare but real, and encoding/xml only
// understands UTF-8.
func stripBOM(r io.Reader) io.Reader {
	br := bufio.NewReaderSize(r, 4096)

	head, _ := br.Peek(3)
	if len(head) >= 3 && bytes.Equal(head[:3], []byte{0xEF, 0xBB, 0xBF}) {
		_, _ = br.Discard(3)
		return br
	}
	if len(head) >= 2 {
		switch {
		case head[0] == 0xFF && head[1] == 0xFE:
			_, _ = br.Discard(2)
			return unicode.UTF16(unicode.LittleEndian, unicode.IgnoreBOM).NewDecoder().Reader(br)
		case head[0] == 0xFE && head[1] == 0xFF:
			_, _ = br.Discard(2)
			return unicode.UTF16(unicode.BigEndian, unicode.IgnoreBOM).NewDecoder().Reader(br)
		}
	}
	return br
}

var encodingAttrRE = regexp.MustCompile(`(?i)encoding\s*=\s*("([^"]*)"|'([^']*)')`)

// retag rewrites the encoding in the XML declaration. encoding/xml validates
// UTF-8 itself and never calls CharsetReader for a file that claims to be
// UTF-8, so a mislabeled windows-1251 file can only be recovered this way.
func retag(r io.Reader, charset string) io.Reader {
	br, ok := r.(*bufio.Reader)
	if !ok {
		br = bufio.NewReaderSize(r, 4096)
	}

	head, err := br.Peek(512)
	if len(head) == 0 || (err != nil && !errors.Is(err, io.EOF)) {
		return br
	}

	end := bytes.Index(head, []byte("?>"))
	if end < 0 {
		return br
	}

	decl := head[:end]
	if !encodingAttrRE.Match(decl) {
		return br
	}

	patched := encodingAttrRE.ReplaceAll(decl, []byte(`encoding="`+charset+`"`))
	rest := append([]byte(nil), head[end:]...)
	_, _ = br.Discard(len(head))

	return io.MultiReader(bytes.NewReader(patched), bytes.NewReader(rest), br)
}

// charsetReader decodes legacy encodings (windows-1251, koi8-r, ...) that
// encoding/xml does not know about.
func charsetReader(charset string, in io.Reader) (io.Reader, error) {
	name := strings.TrimSpace(charset)
	if name == "" {
		return in, nil
	}

	enc, err := htmlindex.Get(name)
	if err != nil {
		return nil, fmt.Errorf("fb2: unsupported charset %q: %w", charset, err)
	}
	return enc.NewDecoder().Reader(in), nil
}
