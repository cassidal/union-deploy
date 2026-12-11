# Разработка и проверка

## Текущий рабочий срез

Реализованы проверка форматов, служба, постоянное хранилище и управление через Unix API/SSH. Реализован исполнитель версионированных планов и восстановление шагов. Docker runtime исполняет Nepod apply/reconcile; ручной stop-and-copy бэкап Vaultwarden и изолированное restore.verify реализованы; удалённая restic-доставка и восстановление из B/C реализованы. На этапе 9 добавлены расписание, сохраняемые повторы и лимиты staging. Диагностическая команда обращается к Docker только для чтения `/version`.

Команды `union` и `union-agent` имеют общие диагностические подкоманды; `serve` и `rpc` доступны только в `union-agent`:

| Команда | Действие |
| --- | --- |
| `help` | Список реализованных команд и границы текущего этапа |
| `version` | Версия программы, протокола и Go toolchain |
| `validate <file или ->` | Проверка одного ресурса в YAML/JSON; `-` читает stdin |
| `validate-request <file или ->` | Проверка одного JSON-запроса протокола |
| `doctor` | Проверка SQLite, ОС/архитектуры, systemd, прав, диска, Docker и restic и встроенного rest-server |
| `doctor --sqlite-only` | Проверка встроенного SQLite в памяти, без диагностики окружения |
| `union-agent serve` | Запуск службы: блокировка, проверка/миграции БД, Unix API, корректная остановка |

Управляющие команды `union hosts add/list`, `capabilities`, `apply`, `status`, `operation get`, `backup run`, `backup deliver`, `restore verify` и посредник `union-agent rpc` описаны в [руководстве API/SSH](agent-api.md). Неподдерживаемые команды завершаются с ошибкой. Флаги службы и диагностики описаны в [руководстве службы](agent-service.md).

Коды завершения: 0 — операция проверки успешна, 1 — ошибка входных данных/ввода-вывода/проверки, 2 — неверные аргументы или неподдерживаемая команда. Успех проверки ресурса возвращает `scope: offline-schema-only`: наличие secret/destination references на VPS не проверялось.

## Сборка

Для повторения исходной сборки используйте Go 1.26.1; директива `go` в `go.mod` задаёт минимальную версию, а точная использованная версия записана в `toolchain.lock.json`. Зависимости закреплены в `go.mod` и `go.sum`.

```sh
go mod download
make check build
make linux
```

`make check` запускает тесты, `go vet` и проверку gofmt. `make build` создаёт бинарники для текущего хоста. `make linux` собирает Linux amd64 с `CGO_ENABLED=0` и `-trimpath`. Компилятор C и установленная системная SQLite для этой сборки не нужны.

Артефакты помещаются в `bin/`, который исключён из VCS. Команда `make clean` удаляет только этот каталог.

При ограниченном доступе к стандартным Go-кешам можно указать отдельные каталоги:

```sh
GOCACHE=/tmp/union-go-build GOMODCACHE=/tmp/union-go-mod GOPATH=/tmp/union-go make check build linux
```

Для первоначальной загрузки зависимостей необходим сетевой доступ. После загрузки сборка не требует доступа к runtime registry.

## Примеры

```sh
./bin/union validate examples/vaultwarden.yaml
./bin/union validate examples/backup-repository.yaml
./bin/union validate examples/backup-destination.yaml
./bin/union-agent doctor --sqlite-only
```

В примере Vaultwarden закреплён digest multi-platform image index для `vaultwarden/server:1.37.4`, включающий Linux amd64. Digest получен из Docker Hub; пример содержит вымышленные домены и ссылки на ещё не созданные секреты.

`validate` не печатает значения environment и содержимое конфигурации. В ответ входят только тип ресурса, ID, версия схемы и ссылки. Ошибки разбора не включают произвольные значения из документа.

## Структура кода

```text
cmd/union/          локальная команда
cmd/union-agent/    команда агента
internal/cli/      разбор команд, вывод и коды завершения
internal/spec/     ресурсы, строгий YAML/JSON и семантическая валидация
internal/api/      HTTP/JSON через Unix-сокет, admission, запросы/ответы
internal/inventory/ приватный атомарный инвентарь VPS
internal/transport/ системный OpenSSH, проверка host key, ограниченные RPC
internal/secrets/  проверка приватных файлов секретов
internal/privatefs/ общие проверки файлов, каталогов и flock
internal/wire/     ограниченный по размеру и глубине JSON-декодер
internal/state/    типы операций, запусков бэкапа и доставок
internal/store/    блокировка, SQLite, миграции, конфигурации и журнал операций
internal/agent/    жизненный цикл демона и структурированные логи
internal/executor/ планы, worker pool, наблюдение результата, повторы и recovery
internal/docker/   официальный Docker SDK, Unix API, negotiation, события
internal/nepod/    Docker-план, защита постоянных данных, health и reconcile
internal/process/ дочерние процессы, таймауты, завершение process group
internal/doctor/  read-only диагностика окружения
internal/hostinfo/ CPU, память Linux и свободное место state-dir для status
deploy/systemd/   устанавливаемый unit-файл
deploy/testing/   одноразовый образ для проверки systemd и OpenSSH
scripts/          black-box проверки жизненного цикла, systemd и SSH
examples/          ресурсы без значений секретов
```

Пакеты `internal/docker` и `internal/nepod` содержат Docker-адаптер, план запуска и reconcile. `internal/backup` копирует остановленные данные и создаёт manifest; жизненные циклы бэкапа и проверки восстановления реализованы в `internal/nepod/backup.go` и `restore.go`. Scheduler, restic-доставка и recovery kit реализованы на этапах 8–10. Текущий код не содержит заглушек, объявляющих операции выполненными.

## Версии

Исходный набор записан в [toolchain.lock.json](../toolchain.lock.json). Библиотеки, которые уже используются, также присутствуют в `go.mod`. Docker SDK подключён в Go-модуле.

| Компонент | Версия / состояние |
| --- | --- |
| Go | 1.26.1 |
| SQLite-драйвер | modernc.org/sqlite v1.61.0 |
| SQLite внутри драйвера | 3.54.1, получено вызовом sqlite_version() |
| YAML | go.yaml.in/yaml/v3 v3.0.5 |
| Разбор ссылок Docker image | github.com/distribution/reference v0.6.0 |
| Docker Engine | 29.9.2, проверен в изолированном Linux arm64 стенде |
| Docker Go client | github.com/moby/moby/client v0.6.2, используется |
| Docker API module | github.com/moby/moby/api v1.56.1, зависимость выбранного клиента |
| restic | 0.19.1, клиент `/usr/local/bin/restic` |
| rest-server | 0.14.0, встроенный handler в managed container |
| Vaultwarden | 1.37.4, образ закреплён в примере |

Версия модуля API не заменяет согласование версии протокола с Docker Engine. Адаптер включает negotiation: требуется Linux Engine с максимальной API не ниже 1.44 и минимальной не выше 1.56; клиент ограничен API 1.56. Podman compatibility API не поддерживается.

Источники версий: [Go module proxy](https://proxy.golang.org/), [Docker client v0.6.2 go.mod](https://proxy.golang.org/github.com/moby/moby/client/@v/v0.6.2.mod), [релизы restic](https://github.com/restic/restic/releases), [rest-server v0.14.0](https://github.com/restic/rest-server/releases/tag/v0.14.0), [Vaultwarden 1.37.4](https://github.com/dani-garcia/vaultwarden/releases/tag/1.37.4), [релизы Moby](https://github.com/moby/moby/releases).

## Проведённые проверки первого этапа

На macOS arm64 с Go 1.26.1 выполнены:

- `go test ./...`: валидация схем, повторяющиеся/неизвестные поля, ограничения, ссылки, отсутствие утечки значений, протокольные предусловия и SQLite-транзакции.
- `go vet ./...` и проверка gofmt.
- Сборка двух host-бинарников и двух статических Linux amd64 бинарников.
- Запуск CLI на всех трёх примерах ресурсов.
- Настоящая SQLite: commit, закрытие, повторное открытие файла и чтение значения; проверка rollback.

Linux amd64 бинарник запущен в одноразовом контейнере Ubuntu 24.04 через уже работающую Podman VM на arm64-хосте, с эмуляцией amd64. Проверены `union-agent doctor` и валидация Vaultwarden. Проект был смонтирован только для чтения; сеть контейнера отключена. Digest использованного Ubuntu-образа: `sha256:78d4744ead1f5b19b04d0df558ab182a5300903900755e515b2ca4d10eb2044d`.

Это результаты первого этапа. Дополнительные проверки службы и миграций второго этапа описаны в [руководстве службы](agent-service.md). Проверки Docker/Vaultwarden этапа 5 описаны в [руководстве runtime](agent-docker.md). Локальные бэкапы реализованы на [этапе 6](agent-backup.md); изолированное восстановление — на [этапе 7](agent-restore.md). Сетевые бэкапы реализованы на [этапе 8](agent-remote-backup.md); автоматическая активация отсутствует, ручная описана в [runbook](operations.md). `doctor` возвращает `deploymentReadiness: not-checked`.

## Приёмка и выпуск

Для этапа 12 добавлены воспроизводимый локальный VM-стенд, пакет выпуска и установщик. [Результаты и ограничения приёмки](release-validation.md), [установка, обновление и аварийное переключение](operations.md). [Состояние оператора](agent-status.md) реализовано на этапе 11. [Комплект восстановления и обслуживание](agent-recovery.md) реализованы на этапе 10. [Расписание и лимиты этапа 9](agent-scheduler.md) реализованы. Удалённые бэкапы описаны в [руководстве](agent-remote-backup.md). Проверка локального восстановления описана в [руководстве](agent-restore.md). Локальные бэкапы описаны в [руководстве](agent-backup.md). Проверки Docker описаны [отдельно](agent-docker.md), очередь и recovery — в [руководстве исполнителя](agent-executor.md).


## Испытание этапа 10

В одноразовом Linux Docker-in-Docker стенде запускайте `scripts/check-docker.py /work/bin/linux-arm64 --manage-daemon --check-recovery --check-schedule` (для amd64 — соответствующие бинарники). `check-recovery.py` вызывается этим сценарием после создания проверенных B/C snapshots. Он проверяет encrypted kit, retention/pins, отказ stale plan, gate и quota status, затем отключает A/убирает его state-dir и поднимает отдельный пустой Docker daemon в изолированном сетевом namespace с недоступным registry. Login/cipher/attachment восстанавливаются независимо из B и C. Квота fixture увеличена до 1 GiB, staging — до 1 GiB/двух копий, поскольку v2 включает несжатый Docker-архив.

## Испытание этапа 11

`make check build linux` проверяет весь проект и сборки. `go test -race ./internal/api ./internal/cli ./internal/store ./internal/agent ./internal/hostinfo` проверяет изменённые компоненты с race detector (локальные Unix-сокеты должны быть разрешены). Тест API дополнительно создаёт 60 Nepod с 64 назначениями каждый и проверяет, что ограничение размера страницы не теряет ресурсы.

В одноразовом Ubuntu amd64-контейнере под эмуляцией прошли store/api/cli/hostinfo test-бинарники (запуск из `/work/internal/<package>`). Расширенный `scripts/check-ssh.py` прошёл через настоящий OpenSSH с одним доступным endpoint и двумя неверными host keys: capacity Linux, частичный результат флота, text/JSON, ожидание runtime, SIGKILL и отсутствие секретов. Стенд не использует рабочие VPS/ключи и не требует внешней сети. Полный Docker recovery-сценарий этапа 10 здесь не повторялся: исполнение контейнеров и бэкапов не менялось.

## Испытание этапа 12

`make release` собирает статический пакет Linux amd64; `RELEASE_ARCH=arm64` выбирает локальную тестовую платформу. Предварительно загрузите проверенный restic через `scripts/fetch-restic.py`. `python3 scripts/test-release.py` проверяет повторяемость архива, полную опись SHA256 и защиту от перезаписи. `scripts/check-vms.py` создаёт отдельные Ubuntu VM, выполняет сетевые и дисковые сбои, SIGKILL и настоящие reboot, восстанавливает новый D без A/registry. Подготовка требует сети; сами резервные копии и восстановление используют внутреннюю сеть стенда. Полная команда и evidence — в [отчёте](release-validation.md).

## Локальный dashboard

`union ui` включает embedded HTML/CSS/JavaScript и локальный HTTP API в том же бинарнике. Backend `internal/dashboard` использует общий `internal/fleet`, строгий `internal/transport` и отдельный приватный журнал запросов. UI не добавляет зависимости в Go-модуль, не меняет протокол агента и не требует Node.js при запуске. [Запуск, тесты и ограничения](dashboard.md). После изменения assets пересоберите `make build`, перезапустите UI и обновите страницу: hot reload нет.
