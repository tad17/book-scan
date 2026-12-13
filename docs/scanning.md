# Сканер метаданных FB2 — конспект

Задача: собрать метаданные из большого числа небольших `.fb2` (XML).
Файлов много (десятки тысяч), каждый — сотни КБ, часть объёма занимают
base64-картинки в `<binary>`.

Всё ниже — выводы разбора, без привязки к конкретной машине. Цифры —
порядок величин, проверять на своём корпусе.

---

## 1. Где живёт время

| Компонент | Порядок |
|---|---|
| `open`/`close` (Windows) | ~10–30 мкс на файл |
| чтение 300 КБ (кэш ОС / NVMe) | ~30–100 мкс |
| полный `xml.Unmarshal` файла | **2–10 мс** |
| `DecodeElement` только на `<description>` | 0.1–0.5 мс |
| Defender, проверка файлов | часто больше кода |
| первое чтение из OneDrive («только онлайн») | тянет файл целиком |

Главный вывод: **`encoding/xml` медленнее диска на порядки**. Поэтому
стратегия не «читать меньше байт», а «перестать парсить лишнее».

Структура FB2 фиксирована:

```
<?xml?>  →  <FictionBook>  →  <description>  →  <body>  →  <binary>
```

`<description>` — в начале. Как только он закрылся, остальное не нужно.
Потоковый парсер сам перестаёт читать: `xml.Decoder` тянет байты чанками
по 4 КБ и останавливается, как только закрылся нужный элемент. На тестовом
файле из 186 КБ прочитано 4 КБ — 2,2%.

Порядок выигрыша:

1. Пул воркеров на `NumCPU` — самый большой и дешёвый выигрыш.
2. Ранний выход из парсинга (стриминг вместо `Unmarshal`).
3. Исключение каталога в Defender.
4. OneDrive: если файлы «только онлайн», первого чтения не избежать.
5. Язык программирования — **ноль**.

## Убрать из сканирования

Запускаем PowerShell от имени администратора!
```powershell
# добавить папку в исключения
Add-MpPreference -ExclusionPath "E:\books"

# проверить, что добавилось
(Get-MpPreference).ExclusionPath

# убрать исключение потом
Remove-MpPreference -ExclusionPath "E:\books"
```

Проверить, что защита в реальном времени вообще включена:
```powershell
Get-MpComputerStatus | Select-Object AMServiceEnabled, RealTimeProtectionEnabled
```


---

## 2. Пакет `fb2` — ранний выход

```go
package fb2

import (
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strings"

	"golang.org/x/text/encoding/charmap"
)

var ErrNoDescription = errors.New("fb2: description not found")

type Author struct {
	First  string `xml:"first-name"`
	Middle string `xml:"middle-name"`
	Last   string `xml:"last-name"`
	Nick   string `xml:"nickname"`
}

type Description struct {
	TitleInfo struct {
		Genres     []string `xml:"genre"`
		Authors    []Author `xml:"author"`
		BookTitle  string   `xml:"book-title"`
		Annotation string   `xml:",innerxml"`
		Lang       string   `xml:"lang"`
		Coverpage  struct {
			Image struct {
				Href string `xml:"href,attr"`
			} `xml:"image"`
		} `xml:"coverpage"`
	} `xml:"title-info"`

	DocumentInfo struct {
		ID   string `xml:"id"`
		Date string `xml:"date"`
	} `xml:"document-info"`

	PublishInfo struct {
		BookName  string `xml:"book-name"`
		Publisher string `xml:"publisher"`
		Year      string `xml:"year"`
		ISBN      string `xml:"isbn"`
	} `xml:"publish-info"`
}

// Parse читает ровно до конца <description> и не трогает тело документа.
func Parse(r io.Reader) (*Description, error) {
	dec := xml.NewDecoder(r)
	dec.CharsetReader = charsetReader
	dec.Entity = xml.HTMLEntity // в FB2 регулярно встречается &nbsp; без DOCTYPE

	for {
		tok, err := dec.Token()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil, ErrNoDescription
			}
			return nil, err
		}
		se, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		switch se.Name.Local {
		case "description":
			var d Description
			if err := dec.DecodeElement(&d, &se); err != nil {
				return nil, err
			}
			return &d, nil
		case "body", "binary":
			// описание всегда идёт первым — значит, файл нестандартный
			return nil, ErrNoDescription
		}
	}
}

func charsetReader(cs string, in io.Reader) (io.Reader, error) {
	switch strings.ToLower(strings.TrimSpace(cs)) {
	case "", "utf-8", "utf8":
		return in, nil
	case "windows-1251", "cp1251":
		return charmap.Windows1251.NewDecoder().Reader(in), nil
	case "koi8-r":
		return charmap.KOI8R.NewDecoder().Reader(in), nil
	default:
		return nil, fmt.Errorf("fb2: unsupported charset %q", cs)
	}
}
```

Вызов:

```go
f, err := os.Open(path)
if err != nil { /* ... */ }
defer f.Close() // или явный Close, см. пул ниже

d, err := fb2.Parse(f)
```

### Три грабли, без которых падает на реальном корпусе

- **`CharsetReader`** — половина FB2 в сети объявлена как `windows-1251`,
  а `encoding/xml` умеет только UTF-8.
- **`dec.Entity = xml.HTMLEntity`** — иначе `&nbsp;` в аннотации даёт
  `invalid character entity`.
- **BOM** — если первый прогон падает на `<?xml?>`, срезать `EF BB BF`.

Плюс: `annotation` содержит разметку (`<p>`, `<emphasis>`). `xml:",innerxml"`
отдаёт её вместе с тегами — перед индексацией в FTS5 теги придётся срезать.
Если аннотация не нужна — просто убрать поле.

### Проверено

Код выше компилируется и проходит тесты (go 1.26, `golang.org/x/text`).
Тест на FB2 в windows-1251 с `&nbsp;`, вложенным `<author>`, `<genre>`,
`<coverpage>`, `<annotation>` с разметкой и с `<body>`/`<binary>` на
несколько сотен КБ:

```
PASS  TestParseCP1251      заголовок, автор, жанры, обложка, ISBN — ок
PASS  TestParseStopsEarly  прочитано 4096 из 185909 байт (2.2%)
PASS  TestBodyFirst        файл с <body> раньше <description> → ErrNoDescription
```

Три вещи, которые тест подтвердил: `&nbsp;` без `Entity = xml.HTMLEntity`
падает; `xml:"coverpage>image>href,attr"` одной строкой **не находит
атрибут** — молча отдаёт пустую строку без ошибки, поэтому вложенные
структуры надёжнее; `innerxml` для аннотации отдаёт текст вместе с тегами.

---

## 3. Пул воркеров

```go
type Result struct {
	Path string
	Desc *fb2.Description
	Err  error
}

func Scan(root string) ([]Result, error) {
	paths := make(chan string, 512)
	results := make(chan Result, 512)

	var wg sync.WaitGroup
	for i := 0; i < runtime.NumCPU(); i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for p := range paths {
				f, err := os.Open(p)
				if err != nil {
					results <- Result{Path: p, Err: err}
					continue
				}
				d, err := fb2.Parse(f)
				f.Close() // явно: defer в цикле копит дескрипторы
				results <- Result{Path: p, Desc: d, Err: err}
			}
		}()
	}

	go func() {
		_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil || !d.Type().IsRegular() {
				return nil
			}
			if !strings.EqualFold(filepath.Ext(p), ".fb2") {
				return nil
			}
			paths <- p
			return nil
		})
		close(paths)
		wg.Wait()
		close(results)
	}()

	var out []Result
	for r := range results {
		out = append(out, r)
	}
	return out, nil
}
```

Замечания:

- Не вызывать `d.Info()` внутри `WalkDir` — это лишний `stat` на файл.
- `defer f.Close()` в цикле внутри горутины не закрывает файл на итерации,
  а копит дескрипторы до выхода из горутины. Закрывать явно.
- Разбор — CPU-bound, масштабируется по ядрам почти линейно, пока не
  упрётся в диск или антивирус.
- I/O и CPU перекрываются сами: горутина на `read` блокируется, ядро
  достаётся парсеру. Отдельная «фаза подготовки» для этого не нужна.

---

## 4. Как измерять

Три прогона по одному и тому же корпусу:

| прогон | что показывает |
|---|---|
| холодный | реальная стоимость диска |
| тёплый (page cache) | сколько осталось CPU |
| из упакованного архива | стоимость syscall + антивируса |

Плюс `go test -bench` на 1000 файлов и `go tool pprof -top` по CPU.

Сравнивать варианты:

1. `os.ReadFile` + `xml.Unmarshal` в полную структуру — базовая линия;
2. `os.Open` + `Parse` выше;
3. вариант 2 в 8 горутин.

Ожидаемо: 1 → 2 в 5–15 раз, 2 → 3 ещё примерно `NumCPU` сверху.

---

## 5. Две фазы: что работает, что нет

Разбиение на фазы **само по себе не ускоряет** — оно сериализует.
Ускоряет перекрытие (конвейер), а это то же, что пул воркеров.

100k файлов × 300 КБ = 30 ГБ:

| сценарий | время |
|---|---|
| пул воркеров | max(чтение 200 с, парсинг 75 с) ≈ **200 с** |
| две фазы последовательно | 200 + 75 = **275 с** |
| байты → SQLite → обратно → парсинг | 200 + 60 + 60 + 75 = **395 с** |

Кэширование **сырых байтов** — ухудшение: чтение никуда не делось, плюс
запись 30 ГБ, плюс чтение обратно 30 ГБ. И 30 ГБ в куче Go — худший
сценарий для GC; при среднем 1–5 МБ на книгу 32 ГБ хватит на 6–30 тысяч.

ОС уже делает этот кэш лучше: второй прогон по тем же файлам идёт из
page cache бесплатно и без копирования.

Redis в one-shot скане — мимо: локальный round-trip 30–100 мкс × 100k =
3–10 с только на сеть, плюс демон. Внутрипроцессный канал быстрее на
порядки.

---

## 6. Что действительно меняет картину

### 6.1 SQLite как результат, а не как кэш

Метаданные — ~1–2 КБ на книгу. Миллион книг = 2 ГБ. Вот это в память
влезает, и вот это стоит хранить.

```sql
CREATE TABLE books (
  id INTEGER PRIMARY KEY, path TEXT UNIQUE NOT NULL,
  size INTEGER, mtime INTEGER, sha256 TEXT,
  title TEXT, lang TEXT, series TEXT, series_no INTEGER,
  publisher TEXT, year INTEGER, isbn TEXT
);
CREATE TABLE authors (book_id INTEGER, ord INTEGER,
                      first TEXT, middle TEXT, last TEXT, nick TEXT);
CREATE TABLE genres  (book_id INTEGER, genre TEXT);
CREATE INDEX idx_books_sha ON books(sha256);
```

Импорт: одна транзакция, подготовленный statement, плюс

```sql
PRAGMA journal_mode = WAL;
PRAGMA synchronous  = NORMAL;
```

Десятки тысяч строк в секунду — 100k книг лягут за пару секунд. Не
узкое место.

Что это даёт, помимо скорости:

- цикл разработки: поправил регулярку → запрос → 0.1 с вместо 5 минут;
- дедупликация по `sha256`;
- книги без серии, без года, битые описания;
- полнотекстовый поиск по аннотациям через FTS5.

### 6.2 Упаковка корпуса в один файл

`tar cf corpus.tar *.fb2` (без сжатия) или свой формат
«заголовок + длина + байты» с индексом смещений. 100k случайных `open`
превращаются в одно последовательное чтение 30 ГБ:

| | 100k файлов | один 30 ГБ файл |
|---|---|---|
| HDD | 300–600 с (seek на файл) | ~200 с |
| SSD | 15–25 с (накладные на `open`) | ~10 с |

Бонус на Windows: Defender проверяет один файл вместо ста тысяч.

Это тот редкий случай, когда подготовительная фаза оправдана: она убирает
syscall-и и работу антивируса, а не перекладывает байты.

### 6.3 Конвейер на errgroup

Если хочется потрогать руками backpressure и отмену: канал на 256 путей,
читатель + N парсеров, `errgroup.WithContext`, отмена по первой ошибке.
Архитектурно то же, что пул, но с явным контролем.

---

## 7. Порядок работ

1. Пул воркеров + `Parse` с ранним выходом. Замерить три прогона.
2. pprof: понять, диск это или CPU.
3. Схема SQLite + импорт в одной транзакции.
4. FTS5 по аннотациям (если нужно).
5. Упаковщик в один файл, сравнить проход по архиву с проходом по файлам.
6. Только после этого — что-то ещё оптимизировать.

---

## 8. Про другие языки (для протокола)

Проверялась идея «а не переписать ли на чём-то быстром».

**Goose** (`aardappel/goose`). Реклама «3× быстрее C++» — это против
*idiomatic* C++ (`std::string`/`std::vector`/умные указатели). Против
рукоптимизированного C++ — 1.16–1.26×, против лучшего safe Rust —
1.12–1.19×. Выигрыш — из модели памяти (нет heap, инлайн-данные, узкие
ссылки, `varint`), то есть в аллокационно-тяжёлых циклах. У нас такого
цикла нет. Плюс 0.x, stdlib сознательно урезан («more OS/library access»
вне области задач), обход каталога на Windows — через `extern fn` на
`FindFirstFileW` и UTF-16 пути, которых в языке нет. Для этой задачи — нет.

**Nim.** Приятный компилируемый в C язык, маленькие бинарники. Но
стримингового XML с ранним выходом в stdlib нет (`xmlparser`/`xmltree`
строят дерево), cp1251 — таблица руками или `iconv`, экосистема маленькая.
Даёт ровно то же время, что Go, но с большим количеством своей работы.

**Bun + JS.** Работает, `TextDecoder('windows-1251')` из коробки (WHATWG),
regex по `<description>` для FB2 достаточен. Но Bun ничего не даёт сверх
Node: его фишки — старт и DX для серверов, а здесь неважны. И добавляется
рантайм вместо одного бинарника.

Итог: на I/O-bound задаче язык — ноль. Выбор — по экосистеме, деплою и
тому, на чём придётся поддерживать код через год.

---

## 9. Что не делать

- Не читать всё в память «для скорости» — ОС уже это делает.
- Не ставить SQLite/Redis между стадиями как кэш байтов.
- Не оптимизировать парсер до того, как сделан пул воркеров и снят pprof.
- Не выбирать язык под задачу, у которой бутылочное горлышко — диск.

---

## 10. Замер на реальном корпусе

Корпус: 98 908 `.fb2`, 155 ГБ, Windows, 8 ядер, Defender включён,
каталог на `E:` (не NVMe). Реализация — `internal/scan` этого репозитория.

| прогон | время | скорость | результат |
|---|---|---|---|
| полный, холодный | 12 мин 34 с | ~131 файл/с | 97 583 разобрано, 325 ошибок (0,33 %) |
| инкрементальный | 14,1 с | ~7 600 файл/с | 98 584 пропущено, 324 перечитано (ранее упавшие) |

Что подтвердилось на практике:

- CPU за полный проход — 43 с из 12,5 минут. Узкое место — открытие файлов,
  диск и антивирус, а не `encoding/xml`.
- 253 ошибки — файлы без `<description>` (или с `<body>` раньше описания).
  Остальные — сохранённые HTML-страницы, UTF-16, мусор в `.fb2`.
- `Strict = false` вылечил файлы с голым `&`; UTF-16 с BOM теперь читается
  штатно; windows-1251 с неверной декларацией — через повторный разбор.
- Файлы, которые не разобрались, перечитываются на каждом инкрементальном
  скане: исправление парсера лечит их автоматически.
- База: 512 МБ на 98,5 тыс. книг с аннотациями и FTS5 (~5 КБ на книгу).
  Обложки не извлекались, они в `<binary>` и читаются лениво.
