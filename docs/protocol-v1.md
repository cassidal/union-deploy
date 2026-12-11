# Ресурсы и протокол union/v1

Статус: на этапах 1–3 реализованы схемы, атомарное хранение, идемпотентность, Unix HTTP API, RPC-посредник и SSH-клиент. На этапе 4 добавлены исполнитель планов и восстановление; На этапе 5 добавлен Docker runtime для Nepod и reconcile; на этапе 8 подключены restic и управляемые приёмники. Канонические имена JSON-полей используют camelCase; встречающиеся в архитектурном описании `request_id` и `expected_generation` обозначают те же понятия, а не альтернативные имена полей.

## Общие ограничения

- Не более 1 MiB входных данных и глубина не более 32 вложений.
- Один документ на запрос/файл; дополнительные документы и хвостовые JSON-значения запрещены.
- Имена полей регистрозависимы. Неизвестные и повторяющиеся поля отклоняются, включая одинаковые ключи с JSON escape-последовательностями.
- Идентификаторы имеют длину 1–64: lowercase ASCII letters, digits, дефисы внутри; первый и последний символ — буква или цифра.
- Ресурсы принимаются в JSON или ограниченном YAML. В YAML запрещены anchors, aliases, merge keys, нестандартные теги и нестроковые ключи отображений.
- Протокольный запрос принимается только в JSON.
- `null` запрещён для непустых по типу полей. Указатели на необязательные поля могут иметь `null`; семантическая проверка отклоняет отсутствие обязательного значения, например `expectedGeneration` у apply.
- Значения строк не подставляются в сообщения об ошибках разбора.

## Ресурс

Оболочка каждого ресурса:

```json
{
  "apiVersion": "union/v1",
  "kind": "BackupDestination",
  "metadata": {"id": "backup-b"},
  "spec": {
    "url": "https://backup-b.example.com:8443/vault",
    "caCertSecret": "backup-b-ca",
    "usernameSecret": "backup-b-user",
    "passwordSecret": "backup-b-password",
    "repositoryKeySecret": "backup-b-key"
  }
}
```

`generation` отсутствует в пользовательской спецификации. Агент назначает её транзакционно при apply и возвращать в состоянии и результате принятия. `kind` выбирает одну из трёх схем.

### Nepod

[Полный пример](../examples/vaultwarden.yaml).

Обязательны `state`, `container` и `data`. Допустимые состояния — `running` и `suspended`. `backup` можно не задавать для начального запуска на одном VPS.

- Образ должен иметь корректную ссылку с SHA-256 digest. Mutable tag без digest не принимается.
- Каталоги данных задаются ID, а не путями на хосте. Все объявленные каталоги должны использоваться в mounts, каждый ровно один раз.
- Пути mount внутри контейнера должны быть абсолютными и нормализованными; корень, traversal, повторения и перекрывающиеся mounts отклоняются.
- Публикация приложения разрешена только на `127.0.0.1` или `::1`, с ненулевыми портами. Повторяющийся host binding запрещён.
- HTTP healthcheck обязателен; URL должен обращаться к одному из объявленных loopback bindings, без credentials, query и fragment. Timeout — от 1s до 1m. Будущий HTTP executor не должен следовать redirect на внешние адреса.
- Переменные environment имеют обычные имена `[A-Za-z_][A-Za-z0-9_]*`. Значения не могут содержать NUL. `secrets` связывает имена переменных со ссылками; конфликт с environment запрещён.
- В каждом списке data, mounts, ports и destinations — не более 64 элементов. Environment и secrets вместе — не более 64 записей.
- Бэкап поддерживает `stop-and-copy`, интервал от 1m до 168h и непустой список уникальных destination references. Это допустимый диапазон схемы, а не гарантия производительности или свежести копий.

### BackupRepository

[Пример](../examples/backup-repository.yaml).

Обязательны `listen` (IP и ненулевой порт), положительная `quotaBytes`, `appendOnly: true`, ссылки `tlsCertSecret`, `tlsKeySecret`, `htpasswdSecret`. Агент сам определит путь хранения по ID ресурса. В запросе нельзя указать произвольный путь на VPS или отключить TLS/аутентификацию.

### BackupDestination

[Пример](../examples/backup-destination.yaml).

Обязательны HTTPS URL с нормализованным непустым путём репозитория и ссылки `caCertSecret`, `usernameSecret`, `passwordSecret`, `repositoryKeySecret`. URL не должен содержать логин/пароль, query, fragment или traversal, в том числе percent-encoded.

В первой версии доверие TLS задаётся явно ссылкой на CA certificate. Передаваемый URL имеет обычную схему `https://`; внутренний адаптер restic добавит свой префикс `rest:` при вызове инструмента.

Офлайн-проверка только собирает ссылки. API apply проверяет наличие назначений в БД и приватных файлов секретов на хосте; проверка не подтверждает готовность внешних хранилищ.

## Запросы

Минимальное чтение:

```json
{"apiVersion":"union/v1","method":"capabilities"}
```

```json
{"apiVersion":"union/v1","method":"status","target":{"kind":"Nepod","id":"vault"}}
```

```json
{"apiVersion":"union/v1","method":"operation.get","operationID":"op-1"}
```

`status` без target означает запрос общего состояния: счётчики и страницу ресурсов без конфигурационных значений. Поле `limit` задаёт размер страницы (по умолчанию 100, максимум 200), `cursor` — последнее `Kind/id` из `nextCursor` предыдущего ответа. Страницы упорядочены по kind/id и не являются единым snapshot. С target поля пагинации запрещены. Принятая `generation` и применённая `appliedGeneration` разделены; `executorEnabled=true` при работающем исполнителе, `runtimeEnabled=true` при подключённом Docker-адаптере (доступность Docker проверяется отдельно). У Nepod появилось необязательное `runtime`: `generation`, `containerID`, `state`, `health`, безопасный `errorCode`, `observedAt`. Это сохранённое наблюдение; сравнивайте его generation и время с текущим ресурсом. Ресурс с захваченной блокировкой имеет поле `maintenance`; общие stats дополнены `waitingDriver` и `blocked`. Read-запросы не содержат полей изменения. `capabilities` не принимает target; `operation.get` требует operationID.

Пример изменения:

```json
{
  "apiVersion": "union/v1",
  "method": "apply",
  "requestID": "req-backup-b-1",
  "expectedGeneration": 0,
  "resource": {
    "apiVersion": "union/v1",
    "kind": "BackupDestination",
    "metadata": {"id": "backup-b"},
    "spec": {
      "url": "https://backup-b.example.com:8443/vault",
      "caCertSecret": "backup-b-ca",
      "usernameSecret": "backup-b-user",
      "passwordSecret": "backup-b-password",
      "repositoryKeySecret": "backup-b-key"
    }
  }
}
```

`requestID` обязателен и подчиняется ограничениям ID. `expectedGeneration` — обязательное неотрицательное целое; 0 обозначает создание. `target` и `operationID` не допускаются у apply. Store проверяет значение относительно БД и обеспечивает идемпотентность. Следующая generation должна помещаться в SQLite INTEGER (до 2^63−1); переполнение отклоняется. Проверка ссылок выполняется после поиска повтора, поэтому исчезнувший после принятия секрет не меняет результат повторного запроса.

Ответ после commit (HTTP 202):

```json
{
  "apiVersion": "union/v1",
  "requestID": "req-backup-b-1",
  "result": {
    "operationID": "op-1",
    "generation": 1,
    "status": "accepted"
  }
}
```

Успешный ответ имеет `result`, ошибочный — `error`; одновременно они не возвращаются. `accepted` подтверждает сохранение; `operation.get` возвращает сохранённую операцию; без runtime-обработчика она остаётся queued/waiting_driver либо superseded для устаревшей generation. Это не подтверждение запуска приложения.

## Коды ошибок

| Код | Значение |
| --- | --- |
| `invalid_request` | Неверный JSON, метод, набор полей или предусловия |
| `unsupported_version` | Неподдерживаемая версия оболочки протокола |
| `invalid_resource` | Нарушение схемы/семантики вложенного ресурса, в том числе его версии |
| `request_too_large` | Превышен лимит входных данных |
| `generation_conflict` | Текущая generation отличается от ожидаемой |
| `idempotency_conflict` | requestID уже использован для другого изменения |
| `not_found` | Ресурс или операция не найдены |
| `reference_not_found` | Не найден секрет или назначение |
| `resource_busy_or_unapplied` | Backup/restore требует свободный применённый Nepod |
| `backup_not_ready` | Нет завершённой ready-копии того же Nepod для restore |
| `unavailable` | Зависимость недоступна |
| `internal` | Внутренняя ошибка |

Типы `Operation` и `BackupRun` находятся в `internal/state`. Operation хранится в SQLite, имеет revision и журнал шагов; изменения выполняются через store. BackupRun описывает будущую удалённую доставку; фактическая локальная попытка этапа 6 хранится как store.LocalBackup, связанный с Operation. Механизм выполнения и восстановления шагов реализован в internal/executor; Docker-планы для Nepod подключены; локальный stop-and-copy backup для Nepod реализован на этапе 6, изолированная проверка восстановления (store.LocalRestore) — на этапе 7. Удалённая доставка этапа 8 хранится в store.DeliveryView, с отдельной Operation на назначение.

## Транспорт и пределы

HTTP endpoint: `POST /v1/rpc`, `Content-Type: application/json`, только Unix-сокет. Read-методы возвращают HTTP 200, apply/backup.run/restore.verify — 202, конфликты — 409, отсутствие ресурса — 404, ошибка ссылок — 422, лимит тела — 413, недоступность — 503, остальные ошибки схемы — 400. Неверный HTTP method/type имеет 405/415. Ошибка URL — 404.

Одновременно обрабатывается до 32 запросов. Чтение заголовков ограничено 3s, всего тела — 5s; после полной валидации обработка получает независимый от соединения context с пределом 10s. HTTP write timeout — 15s. Остановка службы прекращает приём и дожидается обработчиков до закрытия SQLite. Если shutdown deadline истёк, соединения закрываются, обработчики отменяются, затем БД закрывается после их завершения. Обрыв соединения не означает отмену или успех изменения: повторите исходный запрос с тем же requestID.

`union-agent rpc` принимает один JSON из stdin до EOF, передаёт через сокет и пишет одну JSON-оболочку в stdout. Полный ответ, включая ошибку API, даёт exit 0; `union` возвращает exit 1 при ошибке API/транспорта, 2 при неверных CLI-аргументах. Ошибки до разбора корректного запроса могут не содержать requestID; клиент считает несовпадение оболочки неопределённым результатом. Максимум входа и ответа — 1 MiB. Произвольный текст ошибок зависимостей не передаётся наружу.

SSH-клиент проверяет версию и requestID ответа, передаёт JSON через stdin фиксированной команды и не повторяет apply с новым ID автоматически. Таймаут SSH-запроса — 25s. Настройка доверия и примеры команд описаны в [руководстве API/SSH](agent-api.md).

## Checkpoint и журнал исполнения

`operation.get` сохраняет поля Operation и добавляет `execution`, `steps`, `stepsTruncated`. Checkpoint содержит planID, stepIndex, phase, attempts, checks, необязательные nextAttemptAt/errorCode. В steps возвращаются последние 200 событий с sequence, name, status, errorCode, recordedAt, phase, stepIndex и attempt; при отсечении начала журнала stepsTruncated=true. Всё читается одной транзакцией. Значения ресурсов и произвольные сообщения обработчиков не возвращаются.

`running` с `execution.phase=blocked` удерживает maintenance: это не успех и не разрешение новой операции изменять ресурс. Значения фаз и политика восстановления описаны в [руководстве исполнителя](agent-executor.md).

## backup.run (этап 6)

```json
{"apiVersion":"union/v1","method":"backup.run","requestID":"vault-backup-1","expectedGeneration":1,"target":{"kind":"Nepod","id":"vault"}}
```

Требуются Nepod target, requestID и положительная expectedGeneration. Resource, operationID и пагинация запрещены. RequestID разделяет глобальное пространство с apply; точный повтор возвращает прежний результат до проверки актуальной generation. Ресурс должен иметь appliedGeneration=current generation и не иметь pending/maintenance; иначе `resource_busy_or_unapplied` (409). Метод не изменяет generation. Ответ accepted имеет тот же формат, что apply.

`operation.get` для type=backup дополнен `backup`: phase, stagingReady, относительный directory для ready, dataCapturedAt, stopConfirmed, errorCode, updatedAt и последние 32 события фаз. Значения секретов и пути/содержимое файлов данных в API не возвращаются. Подробные правила публикации и компенсации — в [руководстве бэкапа](agent-backup.md).

## restore.verify (этап 7)

```json
{"apiVersion":"union/v1","method":"restore.verify","requestID":"vault-restore-1","expectedGeneration":1,"target":{"kind":"Nepod","id":"vault"},"backupOperationID":"op-backup"}
```

Требуются requestID, положительная текущая expectedGeneration, target Nepod и backupOperationID завершённой ready-копии того же Nepod. Источник может быть старой generation. Resource, operationID и пагинация запрещены. Поле backupOperationID запрещено у других методов. Admission атомарно сохраняет request fingerprint, operation и local_restores; namespace requestID общий с apply/backup.run. Проверка точного повтора предшествует проверкам текущей generation и занятости.

Ответ HTTP 202 имеет обычные поля operationID/generation/status=accepted. `backup_not_ready` (422) означает отсутствие подходящего завершённого источника; `resource_busy_or_unapplied` (409) — очередь/maintenance или неприменённую конфигурацию. Generation/idempotency conflicts остаются 409. Restore не меняет resource generation и appliedGeneration.

`operation.get` добавляет `restore` с backupOperationID, phase, containerID, directory (только verified), errorCode, updatedAt и events (последние 32 события). Полный журнал сохраняется в SQLite. Фазы: pending → copying → checking → verified; ошибки и прерывания проходят recovering → failed. `verified` означает проверенную отдельную копию и остановленный изолированный контейнер; активация не выполняется. Незавершённое задание может оставаться running/recovering до доступности Docker и успешной очистки. Подробные гарантии, ограничения и CLI — в [руководстве восстановления](agent-restore.md).

## backup.deliver и удалённый restore.verify (этап 8)

`backup.deliver` принимает requestID, expectedGeneration **назначения**, target `{kind: "BackupDestination", id: "backup-b"}` и backupOperationID завершённой локальной копии. Создаёт независимую operation типа deliver, возвращает HTTP 202. Один requestID принадлежит общему пространству мутаций агента; новая попытка требует нового requestID. Исходный backup после доставки не меняет generation/status.

`operation.get` доставки добавляет `delivery`: operationID, backupOperationID, destinationID, destinationGeneration, phase (pending/uploading/completed/failed), status, snapshotID, errorCode, deliveredAt. Локальный backup показывает массив этих результатов как `backup.deliveries`. SnapshotID появляется только после успешного скачивания и проверки. Отказ одного назначения не отменяет другое.

Для `restore.verify` вместо backupOperationID разрешена ровно одна полная remote source:

```json
{"apiVersion":"union/v1","method":"restore.verify","requestID":"restore-b-1","expectedGeneration":1,"target":{"kind":"Nepod","id":"vault"},"destinationID":"backup-b","destinationGeneration":1,"snapshotID":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}
```

Замените snapshotID действительным 64-символьным lowercase hex ID. Источник должен быть применённым BackupDestination; expectedGeneration относится к Nepod. `restore` в ответе показывает destinationID/destinationGeneration/snapshotID вместо backupOperationID. Проверка и остановленный тестовый контейнер имеют прежнюю семантику; активация отсутствует. Поля remote source на других методах, две одновременные source и неполная source отклоняются.

Схема SQLite 7 сохраняет прежние локальные restore, события и maintenance при миграции. [Подробное руководство](agent-remote-backup.md).

## Автономные операции (этап 9)

SQLite schemaVersion: 8. `capabilities`/`status` добавляют `schedulerEnabled`. При disabled runtime он false; наличие сохранённой policy не означает её исполнение.

`status.resource` и элементы `status.resources` для Nepod добавляют `schedule` (enabled, generation, every, nextRunAt, lastRunAt, lastOperationID, errorCode) и `protection` по назначению (destinationID, dataCapturedAt, ageSeconds, fresh, errorCode). Возраст считается от исходных данных, допускаемая свежесть — два интервала policy. Верхнее поле `staging` содержит bytes/copies/freeBytes, maxBytes/maxCopies, errorCode/observedAt; null означает отсутствие наблюдения.

`operation.get` доставки добавляет `deliveryRetry`: rootOperationID/latestOperationID/attempts/state/nextAttemptAt/errorCode. Исходная failed operation не превращается в completed после успеха другого attempt; `backup.deliveries` показывает все попытки. `backup.stagingState` deleting/deleted и stagingReason обозначают безопасную очистку локального источника; stagingReady при этом false. SnapshotID и история остаются доступны.

Переполнение бюджета очереди даёт `capacity_exceeded` / HTTP 409 без записи запроса. Точный повтор ранее принятого requestID возвращает его операцию до проверки текущего лимита. Локальный restore или delivery удаляемой копии отклоняются с backup_not_ready; remote restore остаётся доступен. [Сроки, лимиты и политика хранения](agent-scheduler.md).


## Этап 10

SQLite schemaVersion: 9. `backup` в operation.get добавляет `stopRequested`: подготовка recovery-артефактов имеет false; значение true сохраняется до первого Docker Stop/restart-policy эффекта. Старые операции мигрируют с true. Версии и fingerprint существующих executor-планов сохранены для безопасного продолжения компенсации при обновлении.

Приватный API добавляет read-only `recovery.export`:

```json
{"apiVersion":"union/v1","method":"recovery.export","target":{"kind":"Nepod","id":"vault"},"recipientKey":"BASE64_32_BYTE_PUBLIC_KEY"}
```

`recipientKey` допускается только здесь; requestID/expectedGeneration/mutation fields не допускаются. Ответ result — `{version:"union-recovery/sealed-v1",recipient:"SHA256_PUBLIC_KEY",ciphertext:"BASE64"}`. В нём нет открытых repository credentials. Метод экспортирует destinations текущей политики, требует применённого поколения каждого destination и закреплённого repository ID. Приватный ключ не передаётся агенту.

Status BackupRepository добавляет live `storage` (usedBytes/freeBytes/quotaBytes/quotaRemainingBytes, maintenance, observedAt, errorCode). Команда `union repository maintain` использует отдельный fixed SSH entry point `union-agent repository-maintain`, а не публичный HTTPS или очередь A. В stdin передаётся ограниченный JSON; в stdout — только план/результат без ключа. Управление потоком и ограничения описаны в [руководстве](agent-recovery.md).

## Status этапа 11

Read-only `status` дополнен `agentVersion`, `host`, `operations`, `operationsMore`, `issues`; summaries содержат `latestOperation`, `protectionState`, `lastRestoreCheck`, `lastVerifiedRestore`, `issues`. `protection` включает snapshot, время доставки и последнюю цепочку retry; возраст по-прежнему считается по времени снятия исходных данных. Запросы, RPC envelope и схема SQLite 9 не изменились. Страница ресурсов ограничена также бюджетом 700 KiB; `limit` — верхняя граница, продолжение через `nextCursor`. [Подробный контракт](agent-status.md).
