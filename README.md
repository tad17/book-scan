# book-scan

Сканер личной библиотеки FB2. Go + Fiber + SQLite на бэкенде, Nue3 на
фронтенде: современный CSS, view transitions, popover API.

## Быстрый старт

```powershell
# 1. UI и бинарник
.\scripts\build.ps1

# 2. проверка окружения (SQLite, FTS5, пути)
.\bin\bookscan.exe doctor

# 3. запуск: http://127.0.0.1:8787
.\bin\bookscan.exe serve --open
```

Разработка (API :8787, Nue с HMR и прокси `/api/` на :4000):

```powershell
.\scripts\dev.ps1
```

Требуется Go 1.26+ и Bun/Nue3 (`nue3 -v`). Для сборки UI нужен только Bun,
для запуска — ничего.

## Что уже есть

- потоковый парсер FB2 с ранним выходом (`<description>` и всё);
- поддержка windows-1251/koi8-r/UTF-16, `&nbsp;`, BOM, голого `&`;
- очистка аннотации до безопасного HTML;
- SQLite-схема с FTS5, миграции, WAL, `ANALYZE` после скана;
- скан библиотеки: пул воркеров, батчевая запись, инкрементальный режим,
  пометка пропавших файлов, отчёт об ошибках;
- живой прогресс по SSE, `bookscan scan` для запуска без сервера;
- каталог: полнотекстовый поиск, фасеты (жанр, язык, теги, годы),
  keyset-пагинация, сортировки, карточка книги;
- теги с источником (`manual`/`ai`) и уверенностью — задел под ИИ-разбор;
- обложки: ленивая распаковка `<binary>`, миниатюры, дисковый кэш, ETag;
- открытие файла и папки из интерфейса;
- встроенный UI: дашборд, каталог, карточка, страница скана, темы.

Дальше: серии и пробелы в них, дубликаты, архивы `fb2.zip`.

## Каталог

```text
Пн → Библиотека: поиск по названию/автору/аннотации, фильтры и сортировки
Клик по книге → быстрый просмотр; «Подробнее» → карточка с тегами и аннотацией
```

Открыть базу напрямую: `%LOCALAPPDATA%\book-scan\library.db`
(512 МБ на 98,5 тыс. книг).


## Сканирование из консоли

```powershell
# добавить каталог и просканировать (первый запуск)
.\bin\bookscan.exe scan "E:\books"

# перечитать всё заново / посчитать sha256
.\bin\bookscan.exe scan "E:\books" --full --hash
```

Повторный скан читает только новые и изменённые файлы: неизменённые
сравниваются по размеру и `mtime`. Каталог запоминается в базе, поэтому
дальше достаточно `bookscan serve` и кнопки «Сканировать» в интерфейсе.


## Структура

```
cmd/bookscan         CLI: serve, doctor
internal/fb2         парсер метаданных
internal/store       SQLite: схема, запросы
internal/api         Fiber: JSON + статика
internal/webui       embed собранного UI
web/                 Nue3-проект
docs/                архитектура, заметки по сканированию
```

Подробно — [docs/architecture.md](docs/architecture.md). Выводы по
производительности парсинга — [docs/scanning.md](docs/scanning.md).

## Конфигурация

`book-scan.yaml` рядом с бинарником или в `%APPDATA%\book-scan\config.yaml`.
По умолчанию база и обложки лежат в `%LOCALAPPDATA%\book-scan\`.

```yaml
listen: 127.0.0.1:8787
roots:
  - E:\books
scan:
  workers: 0    # 0 = NumCPU
  hash: false
```

## Windows и антивирус

Сканирование десятков тысяч файлов упирается в Defender, а не в Go.
Исключение для каталога с книгами (PowerShell от администратора):

```powershell
Add-MpPreference -ExclusionPath "E:\books"
```

Убрать: `Remove-MpPreference -ExclusionPath "E:\books"`.
