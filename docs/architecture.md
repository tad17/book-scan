# Архитектура book-scan

Локальный сканер библиотеки FB2: Go + Fiber на бэкенде, Nue3 (MPA) на
фронтенде, SQLite как хранилище метаданных. Один бинарник, один пользователь,
данные не покидают машину.

## Принятые решения

| Область | Решение | Причина |
|---|---|---|
| Навигация | MPA + нативные cross-document View Transitions | без своего роутера; ссылки `?id=` работают как есть |
| Поставка | один `bookscan.exe` со встроенным UI (`embed`) | запуск двойным щелчком, без Node/Bun в проде |
| Доступ | только loopback + проверка `Host` | защита от DNS-rebinding для `POST /open` |
| БД | SQLite (`modernc.org/sqlite`, чистый Go) | без cgo и gcc, WAL, FTS5 |
| Парсинг | потоковый `<description>` с ранним выходом | `encoding/xml` дороже диска на порядки |
| Скан | walker → пул `NumCPU` → один писатель батчами | I/O и CPU перекрываются, БД не блокируется |
| Прогресс | SSE из памяти, счётчики в БД редко | не долбить БД на каждый файл |
| Обложки | ленивая распаковка `<binary>` + кэш на диске | не читать тела книг при скане |
| Поиск | FTS5 (`unicode61`, префиксы 2–3) | без внешних сервисов; стемминга для ru нет |

### Почему не роутер из `transitions.js`

`site.view_transitions: true` в форке включает `client/transitions.js` —
клиентский роутер (fetch + DOM diff + `startViewTransition`). В нём две
особенности, критичные для этого проекта:

1. при переходе теряется query: `fn(el.pathname, el)` вместо `href`;
2. `history.pushState` вызывается **после** `loadPage`, поэтому компонент
   монтируется, ещё видя старый URL.

Поэтому в `web/site.yaml` стоит `view_transitions: false`, а переходы
включены нативно в `base.css`:

```css
@view-transition { navigation: auto; }
body > header { view-transition-name: site-header; }
main { view-transition-name: page; }
```

Роутер форка можно починить отдельно (мы владеем форком) и включить как
опцию, но основой он не является.

## Каталоги

```
cmd/bookscan/          serve | doctor
internal/
  config/              YAML + флаги, пути по умолчанию
  fb2/                 парсер <description>, cover id, charset/BOM, аннотация
  bookfile/            источник файла (позже: fb2.zip) — интерфейс
  scan/                walker, снимок size/mtime, пул, прогресс, отмена
  store/               SQLite: миграции, запросы, FTS
  library/             сервис-фасад для API и CLI
  cover/               распаковка обложек, миниатюры, кэш
  api/                 Fiber: JSON, SSE, статика
  webui/               embed dist
web/                   Nue3-проект (исходники UI)
  @shared/design/      дизайн-система (слои CSS)
  @shared/ui/          компоненты и острова
  @shared/lib/         api.js, format.js
docs/                  эта архитектура, API, заметки по сканированию
scripts/               dev.ps1, build.ps1
```

Правило зависимостей: `api` и `cmd` знают только `library`; `library`
знает `scan`, `store`, `cover`, `fb2`; `fb2` не знает ни о чём, кроме XML.

## Поток сканирования

```
WalkDir ──► снимок (rel_path → size, mtime) ──► jobs ──► N × fb2.Parse
                                                        │
                          прогресс (atomic) ◄───────────┤
                                                        ▼
                                  results ──► writer (tx ~500 строк) ──► SQLite
```

- Снимок БД читается один раз в map: во время обхода нет ни одного запроса.
- `size` + `mtime` совпали → файл не открывается.
- Записи идут через одну горутину; парсинг никогда не держит блокировку БД.
- Пропавшие файлы не удаляются сразу: `last_scan_id` помечает поколение.
- Ошибки разбора попадают в `scan_issues`, а не роняют скан.

## Схема данных

`roots`, `books` (rel_path + size + mtime + метаданные), нормализованные
`authors` / `book_authors`, `genres` / `book_genres`, `series`, `scans`,
`scan_issues` и FTS5-таблица `books_fts` (`rowid = books.id`, обновляется в
тех же транзакциях).

`books.rel_path` хранится относительно корня: корень можно перенести, не
теряя записи. `content_hash` заполняется только при `scan.hash: true`.

Полная схема: `internal/store/migrations/001_init.sql`.

## HTTP API

| Метод | Путь | Назначение |
|---|---|---|
| GET | `/api/health` | версия, uptime |
| GET | `/api/stats` | счётчики дашборда (успешно разобранные книги) |
| GET | `/api/roots` | каталоги библиотеки |
| POST | `/api/roots` | `{ "path": "E:\\books" }` |
| DELETE | `/api/roots/:id` | убрать каталог (каскадом книги) |
| POST | `/api/scans` | `{rootId?, full?, hash?}` → 202 + прогресс |
| GET | `/api/scans` | история сканов |
| GET | `/api/scans/:id` | прогресс (живой или из БД) |
| GET | `/api/scans/:id/events` | SSE с прогрессом |
| POST | `/api/scans/:id/cancel` | остановить скан |
| GET | `/api/issues` | последние ошибки разбора |
| GET | `/api/books?q=&genre=&lang=&tag=&author=&series=&yearFrom=&yearTo=&sort=&cursor=&limit=` | каталог (keyset) |
| GET | `/api/books/:id` | карточка книги |
| POST | `/api/books/:id/open` | `{folder?}` — открыть файл/папку |
| POST | `/api/books/:id/tags` | `{name, source?, confidence?}` |
| DELETE | `/api/books/:id/tags/:tagId` | снять тег |
| GET | `/api/facets?...` | счётчики фильтров |
| GET | `/api/books/:id/cover` | обложка/миниатюра (M3) |

Любой запрос с чужим `Host` получает 403. Неизвестный `/api/*` — JSON 404.

## Пайплайн скана (M1)

- `scan.Runner` держит один активный скан; повторный запуск — `409`.
- Снимок `rel_path → size/mtime` читается один раз; неизменённые файлы
  только помечаются `last_scan_id` (батчем, одним `UPDATE ... IN`).
  Файлы, которые не разобрались в прошлый раз (`status != 0`), перечитываются
  всегда: исправление парсера лечит их на следующем инкрементальном скане.
- Пул `NumCPU` парсит `<description>`; единственный писатель складывает
  результаты в транзакции по `scan.batch` строк.
- `scans` обновляется раз в секунду, живые счётчики — в памяти; SSE отдаёт
  их каждые 300 мс и закрывается вместе со сканом.
  `scans.heartbeat_at` отличает живой скан (в том числе запущенный из консоли)
  от зависшего: сервер раз в минуту закрывает строки без свежего heartbeat.
  Прогресс скана из другого процесса SSE читает прямо из БД.
- Неудачный разбор — строка книги со `status != 0` и запись в `scan_issues`;
  FTS-строка для таких книг не создаётся. Ошибки хранятся по одной на файл,
  а не накапливаются от скана к скану; успешный разбор снимает запись.
- `xml.Decoder.Strict = false` — реальные библиотеки содержат голый `&` и
  незакрытые теги. Если файл объявлен UTF-8, но это windows-1251, скан
  повторяет разбор с принудительной кодировкой.
- Пропавшие файлы получают `missing = 1` (и удаляются из FTS), но не
  удаляются из базы; недоступный корень не считается «пустым» и не помечает
  свои книги пропавшими.
- `--full` перечитывает всё; `--hash` дополнительно считает sha256.

## Теги и будущий ИИ

```sql
tags(id, name, name_key UNIQUE, kind)
book_tags(book_id, tag_id, source, confidence, PRIMARY KEY(book_id, tag_id))
```

- `source`: `manual` | `ai` | `import`. Ручной тег не перезаписывается ИИ
  (при конфликте остаётся `manual`), `confidence` — 0..1 для ИИ-тегов.
- UI показывает ИИ-теги с пометкой `AI`; фильтр по тегам уже в каталоге.
- `books.ai_data` — зарезервированное JSON-поле для будущего разбора
  (краткое содержание, настроение, оценка качества): сканер его не трогает.
- ИИ-пайплайн сможет писать через тот же `POST /api/books/:id/tags`
  с `source=ai` и уверенностью, не меняя схему.

## Производительность каталога

- `ANALYZE` после каждого скана: без статистики планировщик выбирает
  полный проход по 500-МБ таблице.
- Частичные индексы `WHERE status = 0 AND missing = 0` для сортировок
  (title/year/size) и языков: список отдаётся за ~20 мс.
- Фасеты считаются через JOIN, а не коррелированные `EXISTS`: на 98 тыс.
  книг это разница между секундами и сотнями миллисекунд.
- Список грузится отдельно от фасетов: книги появляются сразу, счётчики
  фильтров дозаполняются.
- Keyset-пагинация по `(sort_key, id)`; OFFSET не используется.

## Фронтенд

- Оболочки страниц — статический HTML, данные приносит остров через `fetch`.
- Острова — `<!doctype dhtml lib>` в `web/@shared/ui/`.
- Импорты в компоненте живут в **верхнеуровневом** `<script>`: внутри
  компонентного скрипта `import` невалиден.
- Общие контроллеры (`@shared/ui/app.js`) подключаются автоматически.
- CSS: `@layer reset, tokens, base, layout, components, utils`,
  OKLCH + `light-dark()`, container queries, ≤3 класса на элемент,
  без `style`-атрибутов.
- Popover API — меню темы; customizable `<select>` — фильтры каталога (M2).
- Аннотация из FB2 очищается на бэкенде до `p/em/strong/sub/sup/br`.

## Dev и prod

```powershell
# разработка: API :8787 + Nue :4000 (прокси /api/)
.\scripts\dev.ps1

# сборка: nue3 build → internal/webui/dist → bookscan.exe
.\scripts\build.ps1

# проверка окружения
.\bin\bookscan.exe doctor
```

В dev прокси работает через `server.url` + `server.routes` в `web/site.yaml`.
SSE через прокси нужно проверить отдельно; запасной вариант — обращаться к
API напрямую и включить CORS.

## Риски и проверки

1. SSE через dev-прокси Bun (`proxy.js` возвращает `fetch`-Response как есть).
2. FTS5 в modernc — проверено: `PRAGMA compile_options` содержит `ENABLE_FTS5`.
3. Defender/OneDrive: исключение каталога и «только онлайн» файлы —
   см. `docs/scanning.md`.
4. Cross-document VT — только Chromium; в остальных браузерах обычный переход.
5. Длинные пути Windows (>260) — проверить на реальном корпусе перед M4.

## План

| Этап | Содержание |
|---|---|
| M0 | каркас, fb2 + тесты, схема, Fiber, дашборд, сборка/embed — **сделано** |
| M1 | пайплайн скана, CLI `scan`, SSE, страница скана, issues — **сделано** |
| M2 | каталог: FTS, фасеты, keyset, карточка, теги (manual/AI) — **сделано** |
| M3 | обложки и миниатюры, VT-полировка, детали UI, темы |
| M4 | серии/пробелы, дубликаты, fb2.zip, watch, CSV, бенчмарки |
