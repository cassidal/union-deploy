# Управление агентом через Unix API и SSH

API принимает конфигурации, сохраняет операции и показывает состояние с локального компьютера. `accepted` подтверждает commit в SQLite. На Linux с Docker runtime Nepod исполняется асинхронно: дождитесь `operation.get: completed`, затем проверьте `runtime.health` и `observedAt` в status. `appliedGeneration` изменяется только после успешного apply. BackupRepository/BackupDestination исполняются тем же Docker runtime; [удалённые копии](agent-remote-backup.md) доставляются отдельными операциями. Метод [backup.run](agent-backup.md) выполняет локальную согласованную копию применённого Nepod. Метод [restore.verify](agent-restore.md) проверяет эту копию в отдельном каталоге и контейнере без сети. [Правила восстановления](agent-executor.md) и [запуск Vaultwarden](agent-docker.md) описаны отдельно.

## Локальная проверка без VPS

Соберите бинарники и запустите агент в отдельном терминале:

```sh
make build
./bin/union-agent serve --runtime disabled --state-dir /tmp/union-agent-dev
```

Во втором терминале:

```sh
./bin/union capabilities --socket /tmp/union-agent-dev/agent.sock
./bin/union apply --socket /tmp/union-agent-dev/agent.sock \
  --file examples/vaultwarden-local.yaml \
  --request-id vault-create-1 --expected-generation 0
./bin/union status --socket /tmp/union-agent-dev/agent.sock --kind Nepod --id vault
```

Пример `vaultwarden-local.yaml` не содержит secret/destination references. В режиме `--runtime disabled` apply остаётся `queued/waiting_driver`; на Linux в режиме `docker` тот же документ запускает приложение. Подставьте `operationID` из ответа apply:

```sh
./bin/union operation get --socket /tmp/union-agent-dev/agent.sock --id op-REPLACE
```

Повторите **точно тот же apply**: вернутся прежние operationID и generation. Для следующего изменения нужен новый requestID и `--expected-generation 1`. Другой документ или другая expected generation со старым requestID дают `idempotency_conflict`; новый requestID с устаревшей generation — `generation_conflict`. RequestID обязателен, автоматически не генерируется и хранится на каждом агенте отдельно. При неизвестном результате после обрыва сохраните исходные файл, ID и expected generation для повтора.

## VPS и инвентарь

На VPS установите службу по [инструкции](agent-service.md#установка-на-тестовый-vps). SSH запускает фиксированную команду `/usr/local/bin/union-agent rpc`, поэтому бинарник должен находиться по этому пути, а служба — слушать `/run/union-agent/agent.sock`. SSH-пользователь должен иметь доступ к приватному сокету: в текущем systemd unit это root. Автоматического sudo нет.

На локальном компьютере нужен `/usr/bin/ssh`. Подготовьте ключ и known_hosts. Сверьте fingerprint сервера по независимому доверенному каналу (например, консоли провайдера) перед добавлением host key; одного результата `ssh-keyscan` для установления доверия недостаточно. Для нестандартного порта запись known_hosts использует `[host]:port`. Неизвестные и изменившиеся ключи отклоняются, автоматического accept-new нет.

```sh
./bin/union hosts add \
  --name vps-a --address 203.0.113.10 --user root --port 22 \
  --identity-file "$HOME/.ssh/union_ed25519" \
  --known-hosts-file "$HOME/.ssh/known_hosts"
./bin/union hosts list
./bin/union capabilities --host vps-a
./bin/union apply --host vps-a --file examples/vaultwarden-local.yaml \
  --request-id vault-create-1 --expected-generation 0
./bin/union status --host vps-a
```

Адрес выше тестовый: замените его своим. Все управляющие команды принимают ровно один транспорт: `--host NAME` либо `--socket PATH`. `--inventory /absolute/private-dir/hosts.json` задаёт другой инвентарь для `hosts` и команд с `--host`. По умолчанию файл расположен в `os.UserConfigDir()/union/hosts.json`: на Linux обычно `~/.config/union/hosts.json`, на macOS — `~/Library/Application Support/union/hosts.json`.

Инвентарь содержит только name, address, user, port и пути к identity/known_hosts; значения ключей туда не копируются. Каталог имеет 0700, файл — 0600. Запись защищена flock и заменяет файл атомарно через rename с fsync. Повтор имени отклоняется; команды изменения/удаления хостов пока отсутствуют. Для ручного редактирования остановите локальные команды, сохраните JSON-формат и права; не удаляйте `.lock` во время работы.

Клиент отключает пользовательский и системный SSH config через `-F /dev/null`: SSH aliases, ProxyJump/ProxyCommand и пользовательские forwarding-настройки не применяются. DNS/IP, порт и пользователь берутся из инвентаря. Включены BatchMode, IdentitiesOnly и StrictHostKeyChecking; выключены парольный вход, интерактивные вопросы, agent/X11 forwarding и запись новых host keys. Зашифрованный ключ можно заранее загрузить в локальный ssh-agent: используется `SSH_AUTH_SOCK`, без пересылки агента на VPS. Семантика опций основана на [ssh](https://man.openbsd.org/ssh) и [ssh_config](https://man.openbsd.org/ssh_config).

JSON запроса передаётся через stdin, не через shell arguments. Общий таймаут — 25s, connect timeout — 5s. Произвольный stderr SSH не выводится; CLI сообщает безопасную категорию ошибки. Первая версия делает один запрос к одному VPS; групповой apply пока не реализован.

## Секреты и назначения бэкапов

Полный [пример Vaultwarden](../examples/vaultwarden.yaml) ссылается на `vault-admin-token`, `backup-b` и `backup-c`. Для его принятия сначала подготовьте секреты на основном сервере и примените оба BackupDestination. Файлы назначения используют ссылки на собственные CA, username, password и repository key. Пример для B находится в [backup-destination.yaml](../examples/backup-destination.yaml); для C нужен отдельный документ с другим ID и соответствующими URL/secret references.

На этом этапе секреты устанавливаются администратором вне API: файл `<state-dir>/secrets/<secret-id>`, владелец — пользователь агента, права 0600, размер от 1 байта до 64 KiB. Каталог secrets — 0700. Symlinks, hardlinks, директории и FIFO отклоняются. Передавайте файлы доверенным защищённым способом, не помещайте значения в аргументы команд или environment конфигурации. Приватность файлов не означает шифрование диска.

Admission проверяет наличие файлов и метаданные, не читает значения и не проверяет содержимое PEM/credentials. BackupDestination должен существовать в локальной БД; это ещё не проверка связи с приёмником. Ссылки проверяются внутри транзакции после поиска повтора и до записи. При отказе конфигурация и операция не создаются. Файлы могут измениться после admission, поэтому runtime-обработчик перепроверяет их перед использованием. API загрузки секретов отсутствует; подготовку приёмников выполняет apply BackupRepository.

## Состояние, RPC и права

`status` возвращает принятые/применённые generations, maintenance и время наблюдения; для Nepod и BackupRepository показывается runtime container/health. `operation.get` дополнительно показывает checkpoint и последние 200 событий журнала. Список ресурсов имеет пагинацию: `--limit 100`, затем `--cursor VALUE` из `result.nextCursor`. Максимум — 200. Ответы разных страниц не составляют единую транзакцию. С `--kind KIND --id ID` возвращается один ресурс. Документы конфигурации, environment и значения секретов наружу не возвращаются.

Посредник можно вызвать локально:

```sh
printf '%s\n' '{"apiVersion":"union/v1","method":"status"}' | \
  ./bin/union-agent rpc --socket /tmp/union-agent-dev/agent.sock
```

Он читает один JSON до EOF, пишет одну оболочку в stdout и не открывает SQLite самостоятельно. Полный протокольный ответ, включая ошибку, означает exit 0; управляющий `union` переводит ошибку API в exit 1. Неверные CLI-аргументы дают exit 2. При недоступном демоне rpc возвращает `unavailable`. [Контракт v1](protocol-v1.md) описывает HTTP endpoint, лимиты и коды ошибок.

Доступ ограничен правами Unix-сокета (0600) и каталога (0700); публичного HTTP listener нет. Дополнительный `<socket>.lock` защищает сокет даже от второго агента с другой БД. После SIGKILL старый сокет удаляется только под блокировкой, если он принадлежит текущему пользователю и попытка подключения возвращает ECONNREFUSED. Обычный файл, symlink или работающий listener агент не заменяет. Администратор VPS и процессы с тем же UID входят в доверенную границу.

## Проверки

```sh
make check build linux linux-test-binaries
go test -race ./...
python3 scripts/check-agent-lifecycle.py bin/union-agent
```

Go-тесты проверяют полный путь CLI → Unix API → SQLite, приватность сокета, безопасное восстановление stale socket, admission/rollback, повторы и конфликты, пагинацию и отсутствие значений конфигурации в ответах. Отдельный тест закрывает соединение во время admission и проверяет commit и ожидание обработчика при shutdown.

Для настоящего OpenSSH используется одноразовый [Containerfile](../deploy/testing/Containerfile) и [check-ssh.py](../scripts/check-ssh.py). Скрипт требует маркер тестового контейнера, создаёт собственные ключи, поднимает sshd только на loopback, проверяет неизвестный/подменённый host key, полный apply, потерянный ответ и повтор после SIGKILL. Реальные SSH-настройки и ключи не используются. Не создавайте тестовый маркер на VPS.

На amd64-хосте:

```sh
podman build --platform linux/amd64 -f deploy/testing/Containerfile \
  -t localhost/union-agent-ssh-test .
podman run --rm --platform linux/amd64 --network none \
  --mount type=bind,src="$PWD",dst=/work,ro \
  --entrypoint python3 localhost/union-agent-ssh-test \
  /work/scripts/check-ssh.py /work/bin/linux-amd64/union
```

На Apple Silicon нативный стенд собирается с `GOOS=linux GOARCH=arm64 CGO_ENABLED=0` для обоих бинарников в `bin/linux-arm64/`, `--platform linux/arm64`, `--build-arg AGENT_BINARY=bin/linux-arm64/union-agent` и `--build-arg TEST_BASE_IMAGE=docker.io/library/ubuntu@sha256:19cad59657037cffa0ac9a48107019b768900ff1071140965827513ac866bd5e`. Default digest в Containerfile относится к amd64.

Это проверки транспорта и долговечности принятого задания, без запуска Vaultwarden или проверки резервного копирования. Результаты systemd и границы production-матрицы описаны в [руководстве службы](agent-service.md).

Результаты третьего этапа (30 октября 2026): `make check`, `go test -race ./...`, сборки macOS arm64/Linux amd64 и lifecycle smoke прошли. Все Go-тесты исполнены в Ubuntu 24.04 amd64 под эмуляцией. Сквозной OpenSSH-сценарий прошёл в Ubuntu 24.04 и на нативном arm64, и на amd64 под эмуляцией; использован OpenSSH 9.6p1 Ubuntu-3ubuntu13.20. Настоящий systemd повторно проверен на arm64 с обновлённым агентом. Проверка на реальном VPS ещё не проводилась.

## Автономность (этап 9)

При Docker runtime применённая backup policy исполняется агентом без управляющего клиента. `schedulerEnabled`, `resource.schedule`, `resource.protection`, `staging` и `operation.deliveryRetry` показывают расписание, backoff, место и свежесть. Ошибка очереди `capacity_exceeded` — HTTP 409. [Политика расписания и удаления staging](agent-scheduler.md).

## Операторская сводка

`union status --all --format text` опрашивает инвентарь с отдельным результатом для каждого VPS. Для одиночного status доступны `--format text|json` (JSON по умолчанию), текущие операции/подсказки, capacity, свежесть данных по назначениям и последняя проверка восстановления. [Формат, семантика и ограничения](agent-status.md).
