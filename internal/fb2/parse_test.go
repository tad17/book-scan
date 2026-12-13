package fb2

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/unicode"
)

const bodyXML = `<?xml version="1.0" encoding="windows-1251"?>
<FictionBook xmlns="http://www.gribuser.ru/xml/fictionbook/2.0" xmlns:l="http://www.w3.org/1999/xlink">
  <description>
    <title-info>
      <genre>sf</genre>
      <genre>detective</genre>
      <author>
        <first-name>Лев</first-name>
        <middle-name>Николаевич</middle-name>
        <last-name>Толстой</last-name>
      </author>
      <book-title>Война и мир&nbsp;— том первый</book-title>
      <annotation>
        <p>Роман-эпопея <emphasis>Льва Толстого</emphasis>.</p>
        <p>Второй абзац &amp; продолжение.</p>
      </annotation>
      <coverpage>
        <image l:href="#cover.jpg"/>
      </coverpage>
      <lang>ru</lang>
      <sequence name="Война и мир" number="1"/>
    </title-info>
    <document-info>
      <id>doc-123</id>
      <date value="2004-01-01">2004</date>
    </document-info>
    <publish-info>
      <book-name>Война и мир. Том 1</book-name>
      <publisher>Эксмо</publisher>
      <year>2004</year>
      <isbn>5-04-000000-1</isbn>
    </publish-info>
  </description>
  <body>
    <section><p>Тело книги, которое мы не должны читать.</p></section>
  </body>
  <binary id="cover.jpg" content-type="image/jpeg">BASE64DATA</binary>
</FictionBook>`

func encodeCP1251(t *testing.T, s string) []byte {
	t.Helper()
	out, err := charmap.Windows1251.NewEncoder().Bytes([]byte(s))
	if err != nil {
		t.Fatalf("encode cp1251: %v", err)
	}
	return out
}

func TestParseCP1251(t *testing.T) {
	d, err := Parse(bytes.NewReader(encodeCP1251(t, bodyXML)))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}

	if got, want := d.Title, "Война и мир\u00a0— том первый"; got != want {
		t.Errorf("title = %q, want %q", got, want)
	}
	if got, want := d.AnnotationText, "Роман-эпопея Льва Толстого.\nВторой абзац & продолжение."; got != want {
		t.Errorf("annotation text = %q, want %q", got, want)
	}
	if got, want := d.Annotation, "<p>Роман-эпопея <em>Льва Толстого</em>.</p>\n<p>Второй абзац &amp; продолжение.</p>"; got != want {
		t.Errorf("annotation html = %q, want %q", got, want)
	}
	if d.Annotation == d.AnnotationText {
		t.Error("annotation html and text should differ")
	}
	if got, want := len(d.Authors), 1; got != want {
		t.Fatalf("authors = %d, want %d", got, want)
	}
	if got, want := d.Authors[0].Display(), "Лев Николаевич Толстой"; got != want {
		t.Errorf("author = %q, want %q", got, want)
	}
	if got, want := d.ISBN, "5-04-000000-1"; got != want {
		t.Errorf("isbn = %q, want %q", got, want)
	}
	if got, want := d.CoverID, "cover.jpg"; got != want {
		t.Errorf("cover id = %q, want %q", got, want)
	}
	if got, want := strings.Join(d.Genres, ","), "sf,detective"; got != want {
		t.Errorf("genres = %q, want %q", got, want)
	}
	if seq, ok := d.Sequence(); !ok || seq.Name != "Война и мир" || seq.Number != "1" {
		t.Errorf("sequence = %+v, ok = %v", seq, ok)
	}
}

func TestParseIsEarly(t *testing.T) {
	padding := bytes.Repeat([]byte("<p>"), 200_000)
	var buf bytes.Buffer
	buf.WriteString(bodyXML[:bytes.Index([]byte(bodyXML), []byte("<body>"))])
	buf.WriteString("<body>")
	buf.Write(padding)
	buf.WriteString("</body></FictionBook>")

	src := bytes.NewReader(buf.Bytes())
	cr := &countingReader{r: src}
	if _, err := Parse(cr); err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if cr.n > 8192 {
		t.Errorf("read %d bytes of %d, expected early exit (<= 8 KiB)", cr.n, buf.Len())
	}
}

func TestParseBodyFirst(t *testing.T) {
	xml := `<?xml version="1.0" encoding="utf-8"?>
<FictionBook><body><section><p>x</p></section></body><description/></FictionBook>`
	if _, err := Parse(strings.NewReader(xml)); !errors.Is(err, ErrNoDescription) {
		t.Fatalf("err = %v, want ErrNoDescription", err)
	}
}

func TestParseNoDescription(t *testing.T) {
	if _, err := Parse(strings.NewReader("<FictionBook></FictionBook>")); !errors.Is(err, ErrNoDescription) {
		t.Fatalf("err = %v, want ErrNoDescription", err)
	}
}

func TestParseBOM(t *testing.T) {
	xml := strings.Replace(bodyXML, `encoding="windows-1251"`, `encoding="utf-8"`, 1)
	data := append([]byte{0xEF, 0xBB, 0xBF}, []byte(xml)...)
	d, err := Parse(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("Parse with BOM: %v", err)
	}
	if d.Year != "2004" {
		t.Errorf("year = %q, want 2004", d.Year)
	}
}

func TestParseUnsupportedCharset(t *testing.T) {
	xml := strings.Replace(bodyXML, `windows-1251`, `x-unknown-enc`, 1)
	if _, err := Parse(strings.NewReader(xml)); err == nil {
		t.Fatal("expected error for unsupported charset")
	}
}

func TestParseLooseAmpersand(t *testing.T) {
	xml := `<?xml version="1.0" encoding="utf-8"?>
<FictionBook><description><title-info>
  <book-title>A & B</book-title>
  <author><first-name>Иван</first-name></author>
</title-info></description></FictionBook>`

	d, err := Parse(strings.NewReader(xml))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if d.Title != "A & B" {
		t.Errorf("title = %q", d.Title)
	}
}

func TestParseAsMislabeledCP1251(t *testing.T) {
	// The file says utf-8 but is actually windows-1251: Parse fails, ParseAs
	// recovers it.
	data := encodeCP1251(t, strings.Replace(bodyXML, "windows-1251", "utf-8", 1))

	if _, err := Parse(bytes.NewReader(data)); err == nil {
		t.Fatal("expected invalid UTF-8 error")
	}

	d, err := ParseAs(bytes.NewReader(data), "windows-1251")
	if err != nil {
		t.Fatalf("ParseAs: %v", err)
	}
	if got, want := d.Authors[0].Display(), "Лев Николаевич Толстой"; got != want {
		t.Errorf("author = %q, want %q", got, want)
	}
}

func TestParseUTF16BOM(t *testing.T) {
	xml := strings.Replace(bodyXML, "windows-1251", "utf-8", 1)
	enc := unicode.UTF16(unicode.LittleEndian, unicode.UseBOM).NewEncoder()
	data, err := enc.Bytes([]byte(xml))
	if err != nil {
		t.Fatal(err)
	}

	d, err := Parse(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("Parse UTF-16: %v", err)
	}
	if got, want := d.Authors[0].Display(), "Лев Николаевич Толстой"; got != want {
		t.Errorf("author = %q, want %q", got, want)
	}
}

func TestNormalizeYear(t *testing.T) {
	cases := map[string]string{
		"2004":               "2004",
		"2004-2005":          "2004",
		"ок. 1910":           "1910",
		"2004 г.":            "2004",
		"год 2004":           "2004",
		"22011":              "",
		"":                   "",
		"99":                 "",
		"2100":               "2100",
		"3000":               "",
		"2020 (переиздание)": "2020",
	}
	for in, want := range cases {
		if got := NormalizeYear(in); got != want {
			t.Errorf("NormalizeYear(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCleanAnnotationMalformed(t *testing.T) {
	htmlOut, text := cleanAnnotation(`<p>незакрытый <emphasis>тег`)
	if text != "незакрытый тег" {
		t.Errorf("text = %q", text)
	}
	if strings.ContainsAny(htmlOut, "<p>") {
		// The fallback may keep nothing but escaped text; tags must not survive.
		if strings.Contains(htmlOut, "<emphasis>") {
			t.Errorf("unsafe html = %q", htmlOut)
		}
	}
}

type countingReader struct {
	r interface{ Read([]byte) (int, error) }
	n int
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += n
	return n, err
}

func FuzzParse(f *testing.F) {
	f.Add([]byte(bodyXML))
	f.Add([]byte{0xEF, 0xBB, 0xBF, '<', 'F', 'i', 'c', 't', 'i', 'o', 'n', 'B', 'o', 'o', 'k', '/', '>'})
	f.Add([]byte(`<FictionBook><description><title-info><book-title>` + strings.Repeat("a", 1000) + `</book-title></title-info></description></FictionBook>`))

	f.Fuzz(func(t *testing.T, data []byte) {
		d, err := Parse(bytes.NewReader(data))
		if err == nil && d == nil {
			t.Fatal("nil description without error")
		}
	})
}
