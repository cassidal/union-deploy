# Удалённые зашифрованные бэкапы (этап 8)

На A работает Vaultwarden и клиент restic 0.19.1. На B и C агент запускает отдельные BackupRepository: постоянный bind mount, TLS 1.3, bcrypt-аутентификация, append-only и квота. Соединения передачи идут напрямую A → B/C по HTTPS; SSH используется только для управления агентами.

После успешного `backup.run` для каждого `spec.backup.destinations` транзакционно создаётся отдельная операция доставки. Локальный backup уже завершён, Vaultwarden работает. Доставка на B не держит maintenance Nepod или C. Snapshot считается доставленным только после скачивания и проверки manifest и всех файлов. В `operation get` локального backup появляются `backup.deliveries` со своими operationID, destinationID/destinationGeneration, phase/status, snapshotID и errorCode.

## Подготовка B и C

Установите агент и Docker по [инструкции](agent-docker.md). На каждом сервере подготовьте приватные secret files (0600, secrets directory 0700):

- `backup-tls-cert`: PEM сертификат с SAN для DNS/IP из URL, при необходимости вместе с цепочкой.
- `backup-tls-key`: соответствующий PEM private key.
- `backup-auth`: htpasswd с bcrypt-хешами; имена пользователей соответствуют формату resource ID. Например, локально можно использовать `htpasswd -B -c <private-file> writer` с интерактивным вводом пароля.

Не используйте одинаковые credentials B/C. Доступ A к backup endpoint не даёт SSH или Docker-доступ к приёмникам. На каждом сервере примените [BackupRepository](../examples/backup-repository.yaml), заменив listen/квоту/secret references своими:

```sh
union apply --host vps-b --file examples/backup-repository.yaml \
  --request-id repository-b-1 --expected-generation 0
union operation get --host vps-b --id op-REPLACE
union status --host vps-b --kind BackupRepository --id vault
```

Повторите для C. Дождитесь `completed` и `runtime.health: healthy`. Probe проверяет TLS handshake локально; реальная аутентификация и связь с A проверяются при apply BackupDestination.

Каталог `<state-dir>/repositories/vault/data` переживает пересоздание контейнера. Агент сохраняет device/inode: пропавший или подменённый каталог не заменяется пустым. Файлы сертификата, ключа, htpasswd и исполняемый файл снимком сохраняются в `repositories/vault/config/<generation>` и монтируются read-only. Для смены материалов нужны обновлённые secret files и новый apply с текущей expected generation. Изменение секрета без нового apply не меняет работающий приёмник.

Приёмник использует Go handler **rest-server 0.14.0**, встроенный в приватный entrypoint `union-agent repository-server`. Он запускается в закреплённом digest образа restic/rest-server; текущий статический бинарник агента копируется отдельно для каждой generation. Обёртка допускает только один путь `/<repository-id>/`, запрещает вложенные хранилища и последовательно выполняет мутации для согласованного учёта квоты. Standalone `rest-server` на хосте не требуется. Обновление бинарника агента само по себе не обновляет уже сохранённый receiver: нужен новый apply BackupRepository.

Docker rootfs read-only, логи контейнера отключены, restart policy `on-failure:3`. Reconcile восстанавливает отсутствующий/остановленный контейнер с прежним каталогом, с тем же бюджетом в 3 ремонта на generation, что у Nepod.

## Подготовка A

Установите именно restic 0.19.1 в `/usr/local/bin/restic`. Для воспроизводимой загрузки официальных артефактов с закреплёнными SHA-256:

```sh
python3 scripts/fetch-restic.py linux_amd64
# На целевом Linux amd64, от root:
install -m 0755 bin/tools/restic-linux_amd64 /usr/local/bin/restic
```

Для B/C отдельно создайте на A secret files CA certificate, username, HTTP password и **repository encryption password**. Последний шифрует данные restic и не передаётся на приёмник. Храните recovery-копии паролей отдельно от A: при потере A и ключей сами файлы на B/C не позволят расшифровать backup.

Подготовьте [BackupDestination](../examples/backup-destination.yaml) для каждого endpoint. Имена repository `config`, `data`, `index`, `keys`, `locks`, `snapshots` зарезервированы протоколом. URL заканчивается `/<BackupRepository.metadata.id>`, не содержит credentials, query или fragment. Сертификат должен быть доверен указанному CA и подходить hostname URL. Небезопасного TLS bypass нет.

```sh
union apply --host vps-a --file backup-b.yaml \
  --request-id destination-b-1 --expected-generation 0
union apply --host vps-a --file backup-c.yaml \
  --request-id destination-c-1 --expected-generation 0
```

Дождитесь `completed` обоих apply. Если endpoint возвращает 404 для config, первое подключение создаёт restic repository v2. Неверные TLS/auth/key не дают разрешения переинициализировать хранилище. Идентификатор репозитория закрепляется в SQLite; повторное подключение к прежнему URL проверяет его. Смена URL новой generation — явное подключение другого хранилища.

Credentials передаются restic только в окружении дочернего процесса, не в argv, SQLite или логи. CA записывается во временный приватный каталог; рабочие каталоги credentials очищаются после команды и при запуске агента. Агент не наследует HTTP proxy и произвольное окружение для restic. Root на A по-прежнему имеет доступ к его секретам.

## Доставка и повтор

Примените Nepod с backup policy:

```yaml
backup:
  method: stop-and-copy
  every: 30m
  destinations: [backup-b, backup-c]
```

С этапа 9 `every` запускает [автономное расписание](agent-scheduler.md). Ручной запуск также доступен:

```sh
union backup run --host vps-a --id vault \
  --request-id backup-2026-10-31-1 --expected-generation 1
union operation get --host vps-a --id op-BACKUP
```

У `backup.deliveries` проверяйте статус каждого назначения. `backup: completed` означает готовность локальной копии; это не подтверждение всех удалённых доставок. Ошибка B не отменяет успешную C.

Для доставки готовой локальной копии вручную или повтора неуспешной попытки:

```sh
union backup deliver --host vps-a --id backup-b \
  --backup-operation op-BACKUP --request-id deliver-b-retry-1 \
  --expected-generation 1
```

Здесь generation относится к **BackupDestination**. Тот же requestID возвращает ту же операцию; для новой попытки нужен новый requestID. Перед upload ищется snapshot со стабильным тегом owner/backup/destination/generation и проверяется его содержимое. Если он уже есть, используется прежний snapshotID.

Если процесс погиб после upload, recovery сначала ищет и проверяет результат. С этапа 9 неудачная recovery-проверка завершает текущую попытку, а следующую назначает сохраняемая цепочка retry: всего 5 попыток, задержки 30 секунд / 2 минуты / 10 минут / 30 минут. Каждая попытка проверяет существующий snapshot перед upload. Во время active/waiting повторная ручная цепочка того же источника/назначения отклоняется. После exhausted/stopped можно создать новую ручную попытку. Ошибочные/неполные snapshots не подтверждаются как успешная доставка; удалённый retention выполняет отдельный [доверенный CLI](agent-recovery.md), без изменения append-only прав A. [Подробная семантика и staging GC](agent-scheduler.md).

## Проверка восстановления из B или C

Локальный staging для этого пути не требуется:

```sh
union restore verify --host vps-a --id vault \
  --destination backup-b --destination-generation 1 \
  --snapshot FULL_64_CHARACTER_SNAPSHOT_ID \
  --request-id restore-from-b-1 --expected-generation 1
```

`expected-generation` относится к Nepod; destination generation и полный snapshotID задают источник. Нельзя одновременно передавать `--backup-operation`. Для C повторите с её destination/snapshotID.

До распаковки проверяются полный состав дерева, допустимые типы файлов, manifest и свободное место. Затем restic проверяет зашифрованные blobs, агент сверяет SHA-256/метаданные, проверяет SQLite и запускает [изолированный тестовый Vaultwarden](agent-restore.md). После проверки контейнер остановлен; рабочий экземпляр не переключается. Копия download удаляется после переноса в restore directory, также при recovery после прерывания. Полный bootstrap на новый VPS без состояния A и активация — следующие этапы.

## Границы и проверки

Append-only запрещает клиенту A удалять или заменять config, snapshots, data/index/key objects. Удаление locks разрешено протоколом restic. A всё ещё может дописать мусор и исчерпать квоту, а администратор B — удалить локальные файлы. Квота rest-server учитывает размер объектов на диске; первоначальный config дополнительно ограничен 64 KiB и fsync перед подтверждением (сразу после создания он может занимать до 64 KiB сверх квоты); она не резервирует место на файловой системе и не включает agent state/config. Нужен запас места на A для staging и полной проверочной загрузки, на B/C — для роста истории.

Текущие операции ограничены временем: apply destination — 1 минута, доставка — до 4 минут полезной работы в шаге 5 минут. Большие наборы/медленные каналы могут завершиться timeout. Manifest ограничен 64 MiB, инвентарь restic — 64 MiB JSON, поиск дубликатов — 100 snapshots на тег. Готовые staging-копии с подтверждёнными доставками могут удаляться под давлением лимита по [политике этапа 9](agent-scheduler.md); недоставленные сохраняются. Verified restore-копии и старые поколения receiver material автоматически не удаляются.

Воспроизводимая интеграция использует только одноразовый Docker-in-Docker стенд из [руководства Docker](agent-docker.md#проверки-и-воспроизведение). Добавьте read-only mount бинарника restic нужной архитектуры в `/usr/local/bin/restic`, затем:

```sh
podman exec union-stage8-runtime python3 /work/scripts/check-docker.py \
  /work/bin/linux-arm64 --manage-daemon --check-remote
```

`--check-remote` включает прежние backup/restore проверки и запускает три агента. Проверяются самостоятельные B/C restore с входом, записью и вложением через API настоящего Vaultwarden, отсутствие local staging, пересоздание receiver, append-only, неверные CA/auth, недоступный B и повтор без дубликата на C. Go-тесты дополнительно проверяют квоту, миграцию схемы 6 → 7 с активным restore и SIGKILL после upload. Restic-тесты требуют `bin/tools/restic-<GOOS>_<GOARCH>` и явно пропускаются без него; скачайте fixture перед запуском.

31 октября 2026 проверены `make check build linux linux-test-binaries`, race detector и ключевые Linux amd64 тесты в Ubuntu 24.04 под эмуляцией. Полный сценарий трёх агентов прошёл с Docker 29.9.2, Vaultwarden 1.37.4, restic 0.19.1 и rest-server 0.14.0 на Linux arm64. Это изолированный стенд; полная перезагрузка реального VPS и публичный HTTPS остаются испытаниями выпуска.


## Дополнение этапа 10

Новые snapshots содержат manifest v2, архив Docker-образа и application secrets внутри restic-шифрования. Доставка проверяет recovery-хеши, а scope tags `union-nepod:<id>` и `union-owner:<owner>` позволяют доверенному CLI обслуживать выбранную историю. HTTPS всегда append-only. При переходе с предыдущей версии обновите BackupRepository новым generation, чтобы заменить скопированный в контейнер агент. [Recovery kit, перенос на чистый хост, retention и координация](agent-recovery.md).
