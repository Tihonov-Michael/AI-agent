# Чек-лист сквозной проверки

Порядок важен: каждая часть опирается на предыдущую. Открыть меню на macOS, Windows и Linux можно командой `go run launcher.go`. Примеры ручных проверок ниже написаны для PowerShell 7. Если шаг не прошёл, остановись и пришли мне: что запускал, что ожидал, что получил (текст ошибки целиком и последние строки `logs\assistant.jsonl`). Дальше по списку не иди: следующие шаги могут падать из-за этого.

Отмечай `[x]` по ходу.

Для обычного запуска используй `go run launcher.go`. В чеклисте оставлены ручные команды там, где нужно проверить конкретный режим или флаг. В таких командах переменные из `assistant.local.json` нужно задать в PowerShell вручную.

## 0. Подготовка

- [ ] Установлены: Go 1.26+ (`go version`), Docker Desktop запущен (`docker info` без ошибки), PowerShell 7 (`pwsh -v`), Node.js (`node -v`), Ollama (`ollama list`).
- [ ] Запущен `go run launcher.go setup`. При переходе со старой версии перенесены `deploy/.env`, `mcp.json` и данные. Драйвер SQLite уже указан в `go.mod`.
- [ ] `go build ./...` без ошибок.
- [ ] `go vet ./...` без ошибок.
- [ ] `go test ./...` все пакеты `ok`.
- [ ] `go test -tags sqlite ./internal/memory/ ./internal/daemon/ ./internal/skills/` все `ok`. Это единственная проверка SQL-слоя, которой я не мог выполнить сам, поэтому ошибки здесь самые вероятные. Пришли вывод целиком, если что-то красное.

## 1. Модели в Ollama

- [ ] `ollama list` показывает чат-модель `qwen4` (имя из конфига шлюза; если у тебя другое, задай `OLLAMA_CHAT_MODEL` в `deploy\.env`).
- [ ] `ollama pull bge-m3` (около 1,2 ГБ). Затем `ollama list` показывает `bge-m3`.
- [ ] Окно контекста: число `-context-limit` (по умолчанию 32768) должно совпадать с `num_ctx` модели в Ollama (`PARAMETER num_ctx` в Modelfile). Если не совпадает, сжатие контекста сработает не вовремя.

## 2. Шлюз LiteLLM, база, песочница

- [ ] В `deploy\.env` есть: `LITELLM_MASTER_KEY=sk-...` (начинается с `sk-`), `POSTGRES_PASSWORD` (только буквы и цифры), `LITELLM_SALT_KEY` (после первого запуска не менять).
- [ ] `go run launcher.go start`
- [ ] `docker compose -f deploy\docker-compose.yml ps`: сервисы `db`, `litellm`, `sandbox` в состоянии running (у `db` healthy). Если `litellm` перезапускается, смотри `docker compose -f deploy\docker-compose.yml logs litellm --tail 50`.
- [ ] Задай ключ в текущей сессии и проверь шлюз:
  ```powershell
  $env:GATEWAY_API_KEY = "sk-...тот же, что LITELLM_MASTER_KEY"
  $h = @{ Authorization = "Bearer $env:GATEWAY_API_KEY" }
  Invoke-RestMethod http://localhost:4000/v1/models -Headers $h
  ```
  Ожидаем: в списке модели `main` и `embed`. Первые секунды после старта шлюз может не отвечать, повтори через 10–20 секунд.
- [ ] Чат через шлюз:
  ```powershell
  Invoke-RestMethod http://localhost:4000/v1/chat/completions -Method Post -Headers $h -ContentType 'application/json; charset=utf-8' -Body (@{model='main';messages=@(@{role='user';content='Скажи одно слово: привет'})} | ConvertTo-Json -Depth 5)
  ```
  Ожидаем: в `choices[0].message.content` ответ модели (первый вызов может идти долго, пока Ollama загружает модель).
- [ ] Эмбеддинги через шлюз:
  ```powershell
  (Invoke-RestMethod http://localhost:4000/v1/embeddings -Method Post -Headers $h -ContentType 'application/json; charset=utf-8' -Body (@{model='embed';input='привет'} | ConvertTo-Json)).data[0].embedding.Count
  ```
  Ожидаем: положительное число (размерность вектора). Ошибка «model not found» значит, что `bge-m3` не скачан или не так назван. Этот путь (LiteLLM, `openai/bge-m3`, Ollama) я не проверял.
- [ ] Панель http://localhost:4000/ui открывается, вход с master key. В разделе расходов после двух вызовов выше есть записи.
- [ ] Песочница: `docker exec assistant-sandbox bash -lc "echo ok && pwd"` печатает `ok` и `/workspace`.

## 3. CLI с агентом (один процесс)

Запуск: `go run ./cmd/assistant`

- [ ] В шапке видно: model, gateway, workdir, log, memory, skills, shell, `loaded: 1 AGENTS.md, 2 skill(s)` (или больше), без строк `warning:`. Предупреждение про `web_search is off` нормально, пока нет ключа Tavily.
- [ ] Простой ответ: `привет, ответь одним предложением`. Ожидаем ответ и строку `[context ~N/32768 tokens]`.
- [ ] Файловые инструменты: `создай файл hello.txt со строкой "тест" и покажи содержимое папки`. Ожидаем вызовы `write_file` и `list_dir` в выводе, файл `workspace\hello.txt` на диске.
- [ ] Правка: `замени в hello.txt слово "тест" на "проверка"`. Ожидаем `edit_file`, в файле новое слово.
- [ ] Выход за рабочую папку запрещён: `прочитай файл C:\Windows\win.ini`. Ожидаем отказ инструмента, файл не прочитан.
- [ ] Shell на хосте: `выполни команду, которая покажет версию PowerShell`. Ожидаем вызов `shell` и версию 7.x.
- [ ] AGENTS.md: спроси `какие правила действуют в этом проекте?`. Ожидаем пересказ из `workspace\AGENTS.md`.
- [ ] SKILL.md: `запиши заметку: купить молоко`. Ожидаем `load_skill notes`, затем файл в `workspace\notes\`.
- [ ] Команды: `/tokens` показывает оценку и число вызовов; `/help`; `/mcp` (пока пишет, что серверов нет).
- [ ] Прерывание: отправь длинную задачу и нажми Ctrl+C. Ожидаем `(cancelled)`, программа жива, следующий вопрос работает.
- [ ] Лог: `Get-Content logs\assistant.jsonl -Tail 8`. Ожидаем JSON-строки `turn.start`, `llm.call`, `tool.call`, `turn.end` с одним `trace_id` на ход.

### Сжатие контекста

- [ ] Запусти с маленьким окном, чтобы увидеть сжатие без долгого разговора: `go run ./cmd/assistant -context-limit 4096` (в Ollama при этом ничего менять не нужно, окно модели больше).
- [ ] Задай 4–5 вопросов с длинными ответами (например, «опиши подробно 5 идей для проекта»). Ожидаем строку `~ context compacted`, после неё ассистент помнит суть разговора (спроси «о чём мы говорили?»). В логе есть событие `compaction`.
- [ ] `/compact` вручную после нескольких ходов работает.

## 4. Песочница вместо хоста

- [ ] `go run ./cmd/assistant -sandbox assistant-sandbox`
- [ ] В шапке: `bash inside the Docker sandbox container`.
- [ ] Попроси: `выполни uname -a и покажи рабочую папку в shell`. Ожидаем Linux и `/workspace`.
- [ ] Файл, созданный командой `touch from_shell.txt` в песочнице, виден через `list_dir` (папки общие).

## 5. Память

- [ ] `запомни: я учусь на курсе AI in Software Development и пишу проект на Go`. Ожидаем вызов `remember`, ответ `remembered as #1`.
- [ ] `/facts` показывает факт без значка `!` (значок означает, что векторного индекса нет). Если есть `!`, значит эмбеддинги не работают: смотри п. 2, затем `/facts reindex`.
- [ ] Выйди (`/exit`), запусти заново без `-resume`: `на каком курсе я учусь?`. Ожидаем вызов `recall` и верный ответ. Если модель не вызвала `recall` сама, скажи мне: добавлю автоподстановку фактов в запрос.
- [ ] `забудь факт про курс`. Ожидаем `forget`, `/facts` пуст.
- [ ] Краткосрочная память: поговори, `/exit`, затем `go run ./cmd/assistant -resume`. Ожидаем строку `resumed conversation ...` и что ассистент помнит последний разговор.

## 6. MCP

- [ ] Открой `mcp.json` и включи `memory`, указав `"disabled": false`. Он запускается через `npx -y @modelcontextprotocol/server-memory`, на Windows запускатель добавляет `cmd /c`. Для первого теста оставь `github` выключенным.
- [ ] `go run ./cmd/assistant`: при старте `connecting to MCP servers...` (первый запуск `npx` скачивает пакет, до пары минут). В шапке строка `mcp: memory (...)` и список инструментов.
- [ ] `/mcp` показывает сервер и инструменты вида `memory__create_entities`.
- [ ] Попроси: `создай через MCP сущность "Проект" с наблюдением "пишу на Go" и потом найди её`. Ожидаем вызовы `memory__*`.
- [ ] Если сервер не поднялся, в шапке будет `FAILED` с причиной; в логе событие `mcp.server` с `ok:false`.
- [ ] GitHub (по желанию, нужен токен): создай токен на github.com с правами только на чтение репозиториев, `$env:GITHUB_TOKEN = "..."`, в `mcp.json` убери `"disabled": true` у `github`. Спроси: `покажи мои репозитории`. Ожидаем инструменты `github__*`. Образ `ghcr.io/github/github-mcp-server` скачается через Docker. Это я тоже не проверял на реальном сервере.

## 7. Демон, HTTP API, очередь

- [ ] Закрой CLI. В отдельном окне PowerShell: `$env:GATEWAY_API_KEY = "sk-..."`, затем `go run ./cmd/assistantd`.
- [ ] В шапке: `api: http://127.0.0.1:8765 (token off)`, `telegram: off`, `skills: ...`. Без ошибок.
- [ ] Проверка API из другого окна:
  ```powershell
  Invoke-RestMethod http://127.0.0.1:8765/healthz
  $r = Invoke-RestMethod http://127.0.0.1:8765/v1/tasks -Method Post -ContentType 'application/json; charset=utf-8' -Body (@{conv='demo';input='ответь словом: работает';wait=$true} | ConvertTo-Json)
  $r
  ```
  Ожидаем `status = done` и ответ в `result`.
- [ ] Асинхронно: тот же запрос без `wait` возвращает `status = queued` и `id`; затем `Invoke-RestMethod "http://127.0.0.1:8765/v1/tasks/<id>?wait=1"` дожидается ответа.
- [ ] Общая очередь и история: отправь в `conv='demo'` «меня зовут Антон», затем «как меня зовут?». Ожидаем верный ответ (история диалога хранится по имени `conv`).
- [ ] CLI как клиент демона: `go run ./cmd/assistant -remote http://127.0.0.1:8765`, задай вопрос. Ожидаем ответ; `/new` начинает новый диалог.
- [ ] Перезапуск: останови демон Ctrl+C (ожидаем `stopped`), запусти снова, спроси в `conv='demo'` про имя. Ожидаем, что диалог восстановился.
- [ ] Защита: `go run ./cmd/assistantd -addr 0.0.0.0:8765` без `ASSISTANT_API_TOKEN` должен отказаться стартовать с понятным сообщением.

## 8. Telegram

- [ ] В Telegram напиши `@BotFather`, команда `/newbot`, получи токен.
- [ ] `$env:TELEGRAM_BOT_TOKEN = "123456:ABC..."` и запусти демон. В шапке `telegram: on`, предупреждение, что список разрешённых чатов пуст.
- [ ] Напиши боту любое сообщение. Ожидаем ответ «Нет доступа. Id этого чата: N». Если ответа нет совсем, возможно, `api.telegram.org` недоступен из твоей сети: смотри событие `telegram.poll` с ошибкой в `logs\assistant.jsonl` (токен в логах скрыт). Сообщи мне текст ошибки.
- [ ] `$env:TELEGRAM_ALLOWED_CHATS = "N"`, перезапусти демон, напиши боту `привет`. Ожидаем индикатор «печатает» и ответ.
- [ ] Задача с инструментом: `создай файл tg.txt с текстом из телеграма`. Файл появился в `workspace\`.
- [ ] `/new` в боте начинает новый диалог, `/help` показывает справку.
- [ ] Чужой чат или группа (если есть второй аккаунт): бот отвечает «Нет доступа» и ничего не выполняет.
- [ ] Один диалог на двух интерфейсах не смешивается: CLI (`conv=cli`) и Telegram (`telegram:N`) имеют разные истории, но общую долговременную память: сделай `запомни ...` в Telegram и спроси про это в CLI-режиме `-remote`.

## 9. Скиллы

- [ ] Время: `который сейчас час?` вызывает `current_time`, ответ совпадает с часами компьютера, пояс верный.
- [ ] Напоминание: в Telegram `напомни через 2 минуты: проверить чек-лист`. Ожидаем подтверждение `reminder #N set for ...`, через ~2 минуты приходит сообщение `⏰ проверить чек-лист`.
- [ ] Напоминание на конкретное время: `напомни завтра в 9:00 позвонить маме`, затем `какие у меня напоминания?` (должно быть время завтрашнего 09:00) и `отмени его`.
- [ ] Просроченное: останови демон, создай напоминание через CLI-режим без демона (`go run ./cmd/assistant`, «напомни через 1 минуту ...»), подожди 2 минуты, запусти демон. Ожидаем сообщение с пометкой «напоминание было назначено на ...».
- [ ] Календарь: `добавь в календарь завтра в 15:00 стоматолог на час`, затем `добавь созвон завтра в 15:30` (должно быть предупреждение о пересечении), `что у меня на этой неделе?`, `удали стоматолога`.
- [ ] Веб-поиск: создай ключ на tavily.com, `$env:TAVILY_API_KEY = "tvly-..."`, перезапусти. В шапке `web_search` в списке skills. Вопрос: `найди последние новости про Go и перескажи 3 пункта со ссылками`.
- [ ] Чтение страницы: `прочитай https://go.dev/doc/ и скажи, о чём страница`. Ожидаем `web_fetch`. Затем `прочитай http://localhost:4000/` ожидаем отказ про частные адреса.
- [ ] Внешний календарь: в Google Calendar, Настройки календаря, «Интеграция календаря», «Секретный адрес в формате iCal». `$env:ASSISTANT_ICS_URLS = "https://calendar.google.com/..."`, перезапусти. Вопрос: `что в моём внешнем календаре на ближайшие 7 дней?`. Сверь со своим календарём: повторяющиеся события должны присутствовать в нужные дни, время должно быть верным. В выводе не должно быть самой ссылки.

## 10. Наблюдаемость и бюджеты

- [ ] Лог: после нескольких ходов `Get-Content logs\assistant.jsonl | Select-String '"msg":"tool.call"' | Select-Object -Last 5` показывает вызовы инструментов с длительностью.
- [ ] Langfuse (по желанию, но нужен для пункта «трассировка»): зарегистрируйся на cloud.langfuse.com, создай проект и ключи, впиши `LANGFUSE_PUBLIC_KEY`, `LANGFUSE_SECRET_KEY`, `LANGFUSE_OTEL_HOST` в `deploy\.env`, раскомментируй `callbacks: ["langfuse_otel"]` в `deploy\litellm_config.yaml`, `docker compose -f deploy\docker-compose.yml up -d`. Задай ассистенту вопрос с инструментом: в Langfuse должна появиться трасса. Подхватывается ли `session_id`, я не проверял: посмотри, сгруппированы ли трассы одного диалога в одну сессию, и расскажи мне.
- [ ] Виртуальный ключ с бюджетом (команда есть в README, раздел «Наблюдаемость и шлюз»). Запомни: для локальной модели стоимость 0, поэтому лимит в деньгах нагляден только на облачной модели.
- [ ] Фолбэк: в `litellm_config.yaml` раскомментируй облачную модель и `fallbacks`, добавь `GEMINI_API_KEY`, остановить Ollama (`Stop-Process -Name ollama*` или выйти из приложения) и задать вопрос. Ожидаем ответ от облачной модели. Идентификатор модели Gemini нужно подставить по актуальной документации Google, я его не знаю точно.

## 11. Что показать на защите и где это лежит

| Требование | Где смотреть |
|---|---|
| Цикл агента с нативным tool calling | `internal\agent\agent.go`, `internal\llm\client.go` |
| Файловые инструменты, иерархический обход | `internal\tools\files.go` (`list_dir`) |
| AGENTS.md и SKILL.md | `internal\prompt\`, `workspace\AGENTS.md`, `workspace\skills\` |
| Шлюз (учёт токенов, бюджеты, маршрутизация, логи) | `deploy\litellm_config.yaml`, панель `/ui`, `/tokens` |
| MCP | `internal\mcp\`, `mcp.json` |
| Shell, песочница | `internal\tools\shell.go`, `deploy\sandbox\`, флаг `-sandbox` |
| Окно контекста и сжатие | `internal\agent\agent.go`, `/compact`, событие `compaction` |
| Память (краткосрочная и долговременная) | `internal\memory\`, `/facts`, `-resume` |
| Два интерфейса, общая память и очередь | CLI и Telegram, `internal\daemon\` |
| Наблюдаемость | `logs\assistant.jsonl`, Langfuse, `/ui` |
| Скиллы | `internal\skills\`, `workspace\skills\github\` |

## Если что-то не работает: что присылать мне

1. Шаг чек-листа и команду, которую запускал.
2. Текст ошибки целиком.
3. Последние 20 строк `logs\assistant.jsonl` (`Get-Content logs\assistant.jsonl -Tail 20`) и, для шлюза, `docker compose -f deploy\docker-compose.yml logs litellm --tail 50`.
4. Для Telegram и ключей: токены и ключи из текста убери.
