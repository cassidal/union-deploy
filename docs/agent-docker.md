# Vaultwarden, Docker и reconcile

Этап 5 запускает один Vaultwarden на одном VPS через сохраняемую очередь агента. Работают загрузка образа по digest, постоянные данные, secret references, запуск/остановка, healthcheck, suspend/resume и reconcile. Ручной локальный бэкап добавлен на [этапе 6](agent-backup.md). Изолированная проверка восстановления добавлена на [этапе 7](agent-restore.md). Удалённая доставка реализована на [этапе 8](agent-remote-backup.md). Расписания и лимиты добавлены на [этапе 9](agent-scheduler.md). Ручное переключение восстановленного экземпляра описано в [инструкции эксплуатации](operations.md). Автоматические активация, усыновление данных агентом и rollback образа отсутствуют.

## Требования

Агент запускается непосредственно на Linux-хосте Docker Engine, с доступом к локальному Unix-сокету и каталогу состояния. Пути bind mounts и loopback healthcheck должны означать одно и то же для агента и daemon. Запуск агента на macOS поверх Docker Desktop, удалённый Docker/TCP и Podman compatibility API не поддерживаются. Стенд с настоящим Docker внутри Podman VM — отдельный Linux-хост, а не использование Podman API.

По умолчанию Linux-служба включает `--runtime docker --docker-socket /var/run/docker.sock`; `--runtime disabled` оставляет только API/хранилище/очередь. На macOS по умолчанию выбран disabled. Служба может запуститься при недоступном Docker: `agent_ready` и `runtimeEnabled=true` показывают готовность API и регистрацию адаптера, но не готовность приложения.

Используется официальный `github.com/moby/moby/client v0.6.2` с negotiation. Требуется Linux Engine с максимальной API не ниже 1.44 и минимальной не выше 1.56; клиент ограничен API 1.56. Другие версии внутри диапазона не считаются протестированными автоматически. Интеграционная база: Docker 29.9.2, API 1.56 и Vaultwarden 1.37.4 с digest из примера. `DOCKER_HOST`, `DOCKER_API_VERSION`, Docker CLI config и credentials из домашнего каталога не используются; private registry login пока отсутствует. [Документация Engine API](https://docs.docker.com/reference/api/engine/).

## Первый деплой

Установите Docker Engine и [службу агента](agent-service.md#установка-на-тестовый-vps). Добавьте VPS в [локальный инвентарь](agent-api.md#vps-и-инвентарь). Скопируйте `examples/vaultwarden-local.yaml` в рабочий файл и замените `DOMAIN` на свой HTTPS-адрес. Этот пример не содержит бэкапов и secret references.

```sh
./bin/union capabilities --host vps-a
./bin/union apply --host vps-a --file vaultwarden.yaml \
  --request-id vault-create-1 --expected-generation 0
./bin/union operation get --host vps-a --id op-REPLACE
./bin/union status --host vps-a --kind Nepod --id vault
```

Подставьте operationID из apply. Дождитесь `status=completed`; у ресурса должны совпасть `generation` и `appliedGeneration`. Затем дождитесь `runtime.generation` этой же версии и `runtime.health=healthy`. Смотрите также время `runtime.observedAt`: status читает сохранённое наблюдение, а не выполняет синхронный Docker inspect.

Для проверки на самом VPS вместо `--host vps-a` используется `--socket /run/union-agent/agent.sock`. Повтор точно того же запроса с прежним requestID возвращает ту же операцию. Новый requestID создаёт новую generation; контейнер при этом заменяется, а каталог данных сохраняется. Обновление имеет простой и не делает автоматический downgrade БД приложения.

Пример запрещает публичную регистрацию (`SIGNUPS_ALLOWED=false`). Для создания первого аккаунта можно временно включить регистрацию в конфигурации, применить новую generation, создать аккаунт через HTTPS и снова выключить регистрацию следующим apply. Делайте это на закрытом тестовом доступе до публикации сервиса. Данные тестового стенда не предназначены для настоящих паролей.

Для остановки измените `spec.state` на `suspended` и примените документ с новым requestID и текущей expected generation. Для запуска верните `running`. В suspended контейнер остановлен и restart policy отключена; данные не удаляются. Остановка самой службы агента оставляет приложение работающим.

## HTTPS и проверка приложения

Контейнер публикует только `127.0.0.1:8080`; внешний доступ обеспечивает reverse proxy на том же VPS. Подготовьте DNS A/AAAA для своего домена, корректный IPv6 при наличии AAAA и доступ к 80/443 для выбранного способа выпуска сертификата. Caddy устанавливается отдельно от агента. Минимальный фрагмент его Caddyfile:

```caddyfile
vault.example.com {
    reverse_proxy 127.0.0.1:8080
}
```

Замените домен и установите такой же `DOMAIN=https://vault.example.com` в Nepod. Caddy проксирует также WebSocket; отдельный порт уведомлений в этом примере не нужен. После проверки конфигурации и перезагрузки Caddy проверьте `https://ваш-домен/alive`, затем вход, запись и чтение записи, загрузку и скачивание вложения через клиент Vaultwarden. `/alive` не проверяет DNS, сертификат или пользовательские данные. [Примеры Vaultwarden](https://github.com/dani-garcia/vaultwarden/wiki/Proxy-examples), [Caddy reverse_proxy](https://caddyserver.com/docs/caddyfile/directives/reverse_proxy).

## Данные и секреты

Для `metadata.id=vault` и `data.id=vault-data` используется `<state-dir>/nepods/vault/data/vault-data`, примонтированный в `/data`. Это каталог Linux-хоста, не writable layer контейнера и не автоматически создаваемый Docker volume.

До создания контейнера агент сохраняет layout, создаёт приватный пустой каталог, фиксирует его device/inode и fsync. Перед дальнейшими действиями он проверяет каталог и родительские компоненты. Исчезновение, замена inode, symlink или небезопасные права дают явную ошибку. Docker bind mount получает `CreateMountpoint=false`. Агент не создаёт пустой каталог взамен ранее подготовленного и не присваивает уже существующий непустой каталог. Изменение data ID/mount target после первого запуска запрещено; миграция данных требует отдельного будущего механизма. Изменившийся device ID после перемонтирования также требует проверки оператором.

Secret references читаются из `<state-dir>/secrets/<reference>` при создании и сравнении контейнера. Файл должен принадлежать пользователю агента, быть обычным, приватным (0600), без symlink/hardlink, непустым, не более 64 KiB и без NUL. Один завершающий перевод строки удаляется. Например:

```yaml
secrets:
  ADMIN_TOKEN: vault-admin-token
```

Это фрагмент `spec.container`; сам секрет подготовьте на VPS защищённым способом до apply. Значение не попадает в API, журнал шагов или конфигурацию в SQLite. Оно передаётся через Docker Env и доступно администратору/Docker inspect. Права 0600 не являются шифрованием диска. Замена содержимого secret reference считается drift и может вызвать применение через reconcile; для управляемой ротации используйте новый reference и новый apply.

## Выполнение и владение

План `docker-nepod-v1` содержит девять сохраняемых шагов: подготовить данные, получить образ, отключить restart старого контейнера, остановить старый, удалить старый, создать нужный, привести его к running/suspended, проверить health, установить restart policy. Шаги проходят через существующий executor и maintenance-блокировку. После неопределённого результата сначала проверяется фактическое состояние.

Имя контейнера детерминировано: `union-<первые 12 символов owner>-<nepodID>`. Labels `io.uniondeploy.owner`, `.nepod`, `.generation`, `.spec` определяют владение и версию. Owner генерируется один раз и хранится в SQLite. Проверяются также image ID/digest, bind mounts, порты, заданные environment и restart policy. Labels не являются защитой от администратора Docker.

Агент не принимает чужой контейнер с занятым именем, не удаляет его и не обходит более новую generation. Дубликаты с теми же labels, paused/dead/removing и конфликт имени требуют вмешательства. Удаление выполняется по ID, без force и без удаления volumes. Клонировать state-dir для второго агента на том же Docker-хосте нельзя.

После подтверждённого health для running включается Docker `on-failure:3`; для suspended используется `no`. Healthcheck агента — GET на объявленный loopback URL с заданным таймаутом, без proxy и переходов по redirect, успешен только HTTP 200. Встроенный HEALTHCHECK образа отключён, чтобы два механизма не выдавали разные статусы. Контейнерные логи ограничены Docker local driver: 10 MiB × 3 файла.

## Reconcile и пределы восстановления

Reconcile выполняется при старте, по событиям контейнеров и каждые 15 секунд; apply сразу исполняет тот же план. События объединяются, разрыв event stream не отключает периодическую проверку. До старта reconcile устанавливаются recovery-барьеры незавершённых операций.

Если применённый Nepod потерял контейнер, остановился вопреки running или изменил управляемую конфигурацию, создаётся внутренняя операция `type=reconcile`. Она использует ту же очередь, journal, неизменяемую generation и maintenance, что и apply. При новом apply или активной операции автоматическое исправление не обходит их. Неуспешный HTTP healthcheck сам по себе только меняет health; контейнер не пересоздаётся бесконечно.

На generation разрешены **три автоматических исправления за всё её время**, с паузой минимум 30 секунд. Бюджет хранится в SQLite и переживает рестарт. Это расходуется и при успешных исправлениях, включая запуск после перезапуска Docker. После исчерпания status показывает `repair_limit`; новая generation после проверки оператором получает новый бюджет. Каждый шаг также ограничен лимитами executor: максимум три попытки эффекта и шесть неуспешных наблюдений. Длительный pull/недоступный Docker/постоянный неуспешный health могут остановить операцию в `running/blocked`.

Blocked сохраняет maintenance и не сбрасывается новым apply или рестартом. Публичного retry/unblock пока нет: не удаляйте SQLite, maintenance или data directory для обхода. Это ограничение текущего прототипа; перед production нужны процедура восстановления blocked-операций и аварийные испытания. При обычном перезапуске Docker успешно применённый stopped-контейнер запускает reconcile, даже если сам Docker его не запустил.

## Проверки и воспроизведение

Go-тесты проверяют потерянный ответ create без дубликата, очередь/reconcile, конфликт владения, пропавшие/подменённые данные, неизменяемый layout, ограничение повторов, секреты, совместимость API, атомарный бюджет исправлений и миграцию v3 → v4 с сохранением maintenance. Существующие тесты executor продолжают проверять настоящий SIGKILL на границах шагов.

30 октября 2026 прошли `make check`, race detector, сборки macOS arm64/Linux amd64 и весь набор Go-тестов в Ubuntu 24.04 amd64 под эмуляцией. Linux arm64 бинарники проверены настоящими OpenSSH и systemd в изолированной Ubuntu. Скрипт ниже прошёл с Docker 29.9.2/API 1.56 и закреплённым Vaultwarden 1.37.4 в Linux arm64 Docker-in-Docker, включая `--manage-daemon`.

Для настоящего Docker используется одноразовый **privileged контейнер внутри тестовой Podman VM**, без Docker-сокета хоста и без пользовательских данных. Нужен исходящий доступ для image pull. Репозиторий монтируется только для чтения. Пример для arm64-хоста:

```sh
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o bin/linux-arm64/union-agent ./cmd/union-agent
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o bin/linux-arm64/union ./cmd/union
podman build -f deploy/testing/Dockerfile.runtime -t localhost/union-agent-stage5-docker .
podman run -d --name union-stage5-runtime --privileged --security-opt label=disable \
  --mount type=bind,src="$PWD",dst=/work,ro localhost/union-agent-stage5-docker
podman exec union-stage5-runtime python3 /work/scripts/check-docker.py /work/bin/linux-arm64 --manage-daemon
podman rm -fv union-stage5-runtime
```

Используйте только выделенный тестовый Docker-хост: скрипт создаёт контейнеры, убивает агент, перезапускает daemon и намеренно перемещает каталог данных. Маркер в тестовом образе предотвращает случайный запуск на обычном VPS.

Сценарий создаёт аккаунт, входит, записывает синтетические opaque-поля cipher и читает их через API после SIGKILL агента, перезапуска Docker/агента, удаления контейнера и suspend/resume. Проверяются также сохранность файла в attachments, идемпотентность, нетронутый чужой контейнер и отказ при потере data directory. Это проверка серверного хранения, не проверка клиентского шифрования или скачивания настоящего вложения. Полное испытание на Ubuntu VPS с перезагрузкой ОС, публичным HTTPS и пользовательским клиентом остаётся в матрице выпуска.
