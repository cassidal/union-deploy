"use strict";
const $ = (s) => document.querySelector(s);
const esc = (v) =>
  String(v ?? "").replace(
    /[&<>"']/g,
    (c) =>
      ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" })[
        c
      ],
  );
const initial = new URLSearchParams(location.hash.slice(1)).get("token");
if (initial) {
  sessionStorage.setItem("union-session", initial);
  history.replaceState(null, "", location.pathname);
}
window.addEventListener("hashchange", () => {
  const next = new URLSearchParams(location.hash.slice(1)).get("token");
  if (next) {
    sessionStorage.setItem("union-session", next);
    history.replaceState(null, "", location.pathname);
    location.reload();
  }
});
let token = sessionStorage.getItem("union-session") || "";
let view = "overview",
  selectedHost = "",
  hostsLoaded = false,
  hosts = [],
  observations = Object.create(null),
  records = [],
  installations = [],
  pollingInstallations = false,
  refreshing = false,
  activeOperation = null;
const busy = new Set();
const IMAGE =
  "vaultwarden/server@sha256:efb3cde962015fcc036b2ea625242248611943b27212ebf4392841fb30fad055";
const titles = {
  overview: ["Обзор инфраструктуры", "Размещение сервисов, доставка копий и состояние узлов.", "+ Добавить VPS"],
  fleet: [
    "Серверы VPS",
    "Узлы локального SSH-инвентаря и состояние агентов.",
    "+ Добавить VPS",
  ],
  nepods: [
    "Сервисы Nepod",
    "Запуск и состояние ваших сервисов на VPS.",
    "+ Развернуть",
  ],
  backups: [
    "Резервные копии",
    "Свежесть данных, независимые хранилища и проверка восстановления.",
    "+ Настроить хранилище",
  ],
  operations: [
    "Операции",
    "Принятые команды, шаги выполнения и безопасные повторы.",
    "Найти операцию",
  ],
};
const words = {
  vault_import_invalid: "Нужен архив tar.gz с одним каталогом данных Vaultwarden и файлом db.sqlite3.",
  vault_import_database: "База в архиве повреждена или не содержит таблиц Vaultwarden.",
  vault_import_space: "На VPS недостаточно места для распаковки архива.",
  vault_import_size: "Размер архива превышает 512 МиБ.",
  vault_import_busy: "Сейчас выполняются другие операции. Повторите загрузку позже.",
  vault_import_failed: "Не удалось передать архив. Проверьте SSH-соединение и версию агента.",
  initial_backup_unavailable: "Не удалось подключить проверенную копию к новому тому.",

  healthy: "Работает",
  unhealthy: "Ошибка healthcheck",
  running: "Выполняется",
  suspended: "Остановлен",
  stopped: "Остановлен",
  queued: "В очереди",
  completed: "Завершено",
  failed: "Ошибка",
  partial: "Частично",
  superseded: "Заменена",
  accepted: "Принято агентом",
  protected: "Копии актуальны",
  stale: "Копии устарели",
  no_copies: "Нет копий",
  unconfigured: "Бэкапы не настроены",
  unknown: "Неизвестно",
  waiting_driver: "Ожидание runtime",
  generation_conflict:
    "Конфигурация уже изменилась. Обновите состояние и откройте форму заново.",
  reference_not_found:
    "Не найдены назначения или файлы секретов на выбранном VPS.",
  resource_busy_or_unapplied:
    "Дождитесь применения конфигурации или завершения текущей операции.",
  invalid_resource_or_request:
    "Проверьте поля: ID, digest образа, адреса, интервал и ссылки на секреты.",
  configuration_not_saved_in_ui:
    "Конфигурация создана вне UI. Импортируйте её исходный YAML/JSON, чтобы изменить без потери настроек.",
  agent_not_installed: "Агент не установлен на сервере.",
  agent_absence_unconfirmed: "Состояние агента изменилось. Обновите сведения о сервере.",
  agent_unavailable:
    "Агент недоступен. Проверьте адрес, SSH-ключ, known_hosts и службу.",
  session_required: "Откройте ссылку текущего запуска union ui.",
  inventory_write_failed_or_duplicate:
    "Имя VPS уже занято или инвентарь недоступен для записи.",
  invalid_resource: "Документ не соответствует схеме ресурса Union.",
  invalid_host_configuration:
    "Проверьте имя, адрес, порт и абсолютные пути к SSH-файлам.",
  host_not_found: "Сервер уже удалён из приложения.",
  host_changed: "Параметры сервера изменились. Обновите страницу.",
  host_busy: "Дождитесь окончания операции с этим сервером.",
  uninstall_failed: "Не удалось подтвердить удаление агента. Проверьте SSH и состояние службы, затем повторите.",
  inventory_remove_failed: "Не удалось сохранить инвентарь. Обновите список серверов и повторите.",
  invalid_request: "Некорректный запрос.",
  pending: "Ожидает",
  skipped: "Не требуется",
  interrupted: "Прервано",
  root_required: "Для управления службой агента нужен SSH-доступ под root.",
  unsupported_os: "Автоустановка поддерживает Ubuntu 24.04 и 26.04.",
  unsupported_arch: "Для автоустановки нужен сервер amd64 (x86_64).",
  systemd_required: "На сервере нужны systemd и flock.",
  preflight_failed: "Не удалось определить окружение сервера.",
  ssh_host_key_failed: "Проверьте fingerprint сервера и файл known_hosts. Неизвестные ключи автоматически не принимаются.",
  ssh_auth_failed: "SSH не принял ключ. Проверьте пользователя, ключ и ssh-agent.",
  ssh_connection_failed: "SSH недоступен. Проверьте адрес, порт и сеть.",
  bundle_not_found: "Пакет агента не найден на локальном компьютере. Запустите union ui с --agent-bundle /абсолютный/путь/пакет.tar.gz и соседним .sha256.",
  invalid_bundle: "Пакет агента повреждён или не подходит для Linux amd64. Проверьте архив и соседний файл .sha256.",
  bundle_changed: "Пакет изменился после первой попытки. Запустите UI с исходным пакетом для повтора.",
  docker_conflict: "Обнаружены конфликтующие пакеты Docker/containerd. Требуется ручная подготовка сервера.",
  docker_version_unavailable: "Закреплённая версия Docker недоступна в официальном репозитории для этой ОС.",
  unsafe_remote_path: "Небезопасные права или symlink в каталоге установки. Проверьте сервер вручную.",
  agent_installation_conflict: "Обнаружена неполная или нестандартная установка агента. Проверьте бинарник и systemd unit.",
  agent_verification_failed: "Агент установлен, но API ещё не готов или несовместим. Проверьте службу и повторите.",
  environment_verification_failed: "Проверка окружения не прошла. Выполните union-agent doctor на VPS, исправьте причину и повторите.",
  remote_command_failed: "Шаг на VPS завершился ошибкой или SSH оборвался. Проверьте сеть и состояние сервера, затем повторите.",
  installation_failed: "Установка завершилась ошибкой. Проверьте сервер и повторите.",
  installation_timeout: "Превышено время установки (45 минут). Проверьте соединение и повторите.",
  installation_interrupted: "UI был остановлен. Удалённый шаг мог завершиться; повтор заново проверит состояние сервера.",
  installation_journal_failed: "Не удалось сохранить шаг установки. Проверьте свободное место и права локального каталога UI.",
  installation_host_changed: "Адрес или SSH-параметры отличаются от первой попытки. Повтор на другой сервер запрещён.",
  installation_host_busy: "На этот адрес уже выполняется установка.",
  installation_closed: "UI завершает работу. Запустите его заново.",
};
const human = (v) => words[v] || v || "—";
const date = (v) =>
  v
    ? new Date(v).toLocaleString("ru-RU", {
        day: "2-digit",
        month: "short",
        hour: "2-digit",
        minute: "2-digit",
        second: "2-digit",
      })
    : "—";
const bytes = (v) =>
  v == null
    ? "—"
    : v >= 1073741824
      ? (v / 1073741824).toFixed(1) + " GiB"
      : v >= 1048576
        ? (v / 1048576).toFixed(0) + " MiB"
        : v + " B";
const age = (v) =>
  v == null
    ? "нет копии"
    : v < 60
      ? "меньше минуты"
      : v < 3600
        ? Math.floor(v / 60) + " мин"
        : v < 86400
          ? Math.floor(v / 3600) + " ч"
          : Math.floor(v / 86400) + " дн";
function badge(text, kind = "") {
  return `<span class="badge ${esc(kind)}">${esc(text)}</span>`;
}
function button(text, action, args = {}, style = "") {
  return `<button class="button ${esc(style)}" data-action="${esc(action)}" data-args="${esc(JSON.stringify(args))}">${esc(text)}</button>`;
}
function message(text) {
  $("#toast").textContent = text;
  $("#toast").hidden = false;
  clearTimeout(message.timer);
  message.timer = setTimeout(() => ($("#toast").hidden = true), 6500);
}
function warn(text) {
  $("#notice").textContent = text;
  $("#notice").hidden = !text;
}
async function api(path, body) {
  const response = await fetch("/api/" + path, {
    method: body === undefined ? "GET" : "POST",
    headers: {
      Authorization: "Bearer " + token,
      ...(body === undefined ? {} : { "Content-Type": "application/json" }),
    },
    body: body === undefined ? undefined : JSON.stringify(body),
    cache: "no-store",
  });
  let result;
  try {
    result = await response.json();
  } catch {
    throw Error(
      "Не удалось прочитать ответ локального UI. Проверьте, что union ui работает.",
    );
  }
  if (!response.ok) {
    if (response.status === 401) warn(human("session_required"));
    throw Error(human(result.error));
  }
  return result;
}
const resources = (kind) =>
  hosts.flatMap((h) =>
    (observations[h.name]?.status?.resources || [])
      .filter((r) => !kind || r.ref.kind === kind)
      .map((r) => ({ ...r, host: h.name })),
  );
const resource = (h, id, kind = "Nepod") =>
  resources(kind).find((r) => r.host === h && r.ref.id === id);
function panel(title, body, subtitle = "", actions = "") {
  return `<div class="panel"><div class="panel-head"><div><h3>${esc(title)}</h3>${subtitle ? `<p>${esc(subtitle)}</p>` : ""}</div>${actions}</div>${body}</div>`;
}
function empty(title, body, action) {
  return `<div class="empty"><div class="empty-symbol">◫</div><h3>${esc(title)}</h3><p>${esc(body)}</p>${action || ""}</div>`;
}
function issues(items) {
  return items?.length
    ? `<div class="issues">${items.map((i) => `<p>${esc(human(i.code || i.errorCode))}${i.nextAction ? `<br><span class="muted">${esc(i.nextAction)}</span>` : ""}</p>`).join("")}</div>`
    : "";
}
function stats() {
  const connected = hosts.filter((h) => observations[h.name]?.complete).length,
    n = resources("Nepod"),
    protectedCount = n.filter((r) => r.protectionState === "protected").length;
  const active = hosts.reduce(
    (sum, h) => sum + (observations[h.name]?.status?.operations?.length || 0),
    0,
  );
  const data = [
    ["СЕРВЕРЫ", hosts.length, "В локальном инвентаре", "▦"],
    ["НА СВЯЗИ", connected + "/" + hosts.length, "Полностью опрошены", "↗"],
    [
      "ЗАЩИЩЕНЫ",
      protectedCount + "/" + n.length,
      "Nepod с актуальными копиями",
      "◷",
    ],
    [
      "ОПЕРАЦИИ",
      active +
        (hosts.some((h) => observations[h.name]?.status?.operationsMore)
          ? "+"
          : ""),
      "Активные на опрошенных VPS",
      "≡",
    ],
  ];
  $("#stats").innerHTML = data
    .map(
      ([l, v, n, i]) =>
        `<div class="stat"><div class="stat-label">${esc(l)}<span>${i}</span></div><div class="stat-value">${esc(v)}</div><div class="stat-note">${esc(n)}</div></div>`,
    )
    .join("");
}
const icon = (name) => `<svg class="icon" aria-hidden="true"><use href="#i-${name}"/></svg>`;
const hostLink = (name) => "#hosts/" + encodeURIComponent(name);
let mappedService = "";
const serviceKey = (r) => r.host + "/" + r.ref.id;
function hostBadge(o) {
  if (!o) return badge("Опрос…");
  if (o.complete) return badge("На связи", "ok");
  return badge(o.reachable ? "Неполный ответ" : "Недоступен", o.reachable ? "warn" : "bad");
}
function tower(main = false) {
  return `<svg class="tower" viewBox="0 0 120 118" aria-hidden="true">
    <path d="m3 85 57-26 57 26-57 28z" fill="#204866" stroke="#5487a5"/>
    <use href="#blade" x="8" y="39"/><use href="#blade" x="8" y="26"/>
    ${main ? '<use href="#blade" x="8" y="13"/>' : ""}
  </svg>`;
}
function hostNode(name, label, main = false) {
  return `<a class="map-node" href="${esc(hostLink(name))}">${tower(main)}<b>${esc(name)}</b><small>${esc(label)}</small></a>`;
}
function topology(nepods) {
  const connected = hosts.filter(h => observations[h.name]?.complete).length;
  const service = nepods.find(r => serviceKey(r) === mappedService) || nepods[0];
  const destinations = service?.protection || [];
  const picker = nepods.length > 1 ? `<select id="mapped-service" aria-label="Сервис на схеме">${nepods.map(r =>
    `<option value="${esc(serviceKey(r))}" ${r === service ? "selected" : ""}>${esc(r.host)} / ${esc(r.ref.id)}</option>`).join("")}</select>` : "";
  let map, caption;
  if (service) {
    const nodes = destinations.map(p => {
      const args = {host: service.host, id: service.ref.id, destination: p.destinationID};
      return `<button class="map-node" data-action="showDestination" data-args="${esc(JSON.stringify(args))}">
        ${tower()}<b>${esc(p.destinationID)}</b><small>${p.fresh ? "Копия актуальна" : p.snapshotID ? "Копия устарела" : "Нет копии"}</small></button>`;
    });
    nodes.splice(Math.floor(nodes.length / 2), 0, hostNode(service.host, "Основной VPS", true));
    map = `<div class="map-scroll"><div class="map ${destinations.length ? "linked" : ""}">${nodes.join("")}</div></div>`;
    caption = destinations.length ? "Назначения резервных копий" : "Назначения не настроены";
  } else if (hosts.length) {
    map = `<div class="map-scroll"><div class="map">${hosts.map(h => hostNode(h.name, "VPS инвентаря")).join("")}</div></div>`;
    caption = "На опрошенных VPS сервисы пока не обнаружены";
  } else {
    map = `<div class="map-empty">${tower()}<div><strong>${hostsLoaded ? "Добавьте первый VPS" : "Загрузка инвентаря…"}</strong>
      ${hostsLoaded ? "<p>После подключения здесь появится ваш сервер.</p>" : ""}</div></div>`;
    caption = "Локальный инвентарь";
  }
  return `<section class="hero"><div class="hero-head"><h2>${icon("route")}Схема размещения</h2>
    ${hosts.length ? `<span class="hero-status ${connected === hosts.length ? "online" : ""}">На связи · ${connected} из ${hosts.length}</span>` : ""}</div>
    ${map}<div class="hero-foot"><span>${destinations.length ? '<i class="wire"></i>' : ""}${caption}</span>
    ${picker || (service ? `<span class="mono">${esc(service.ref.id)}</span>` : "")}</div></section>`;
}
function showDestination({host, id, destination}) {
  const p = resource(host, id)?.protection?.find(item => item.destinationID === destination);
  if (!p) throw Error("Назначение отсутствует в текущем наблюдении.");
  const details = [["Источник", host + " / " + id], ["Данные сняты", date(p.dataCapturedAt)],
    ["Доставка", date(p.deliveredAt)], ["Возраст копии", age(p.ageSeconds)]];
  dialog("Назначение · " + destination, `<dl class="details">${details.map(([label, value]) => detailField(label, value)).join("")}</dl>
    ${p.errorCode ? `<p class="warning-inline">${esc(human(p.errorCode))}</p>` : ""}
    ${p.snapshotID ? button("Проверить восстановление", "verify", {host, id, destination}, "primary") : badge("Нет копии")}`);
}
const operationNames = {
  backup: "Создание бэкапа",
  deliver: "Доставка копии",
  restore: "Проверка восстановления",
  apply: "Применение конфигурации",
};
// The local request journal records RPC methods; agents report execution types.
function operationType(op) {
  return ({"backup.run": "backup", "backup.deliver": "deliver", "restore.verify": "restore"})[op.type] || op.type;
}
function operationName(op) {
  return operationNames[operationType(op)] || op.type;
}
function overviewView() {
  const nepods = resources("Nepod");
  const destinations = nepods.flatMap(r => r.protection || []);
  const latest = destinations.map(p => p.dataCapturedAt).filter(Boolean).sort().at(-1);
  const metrics = [
    ["Сервисы Nepod", nepods.length, "services"],
    ["Последняя копия", latest ? new Date(latest).toLocaleString("ru-RU", {day: "numeric", month: "short", hour: "2-digit", minute: "2-digit"}) : "—", "clock"],
    ["Актуальные назначения", destinations.filter(p => p.fresh).length + " из " + destinations.length, "shield"],
  ];
  const statsHTML = metrics.map(([label, value, glyph]) => `<div class="summary-item"><div>
    <span>${label}</span><strong>${esc(value)}</strong></div><i class="tile-icon">${icon(glyph)}</i></div>`).join("");
  const servers = hosts.slice(0, 3).map(h => `<a class="overview-row" href="${esc(hostLink(h.name))}">
    <i class="tile-icon">${icon("hosts")}</i><span class="item-text"><b>${esc(h.name)}</b><small>${esc(h.address)}</small></span>${hostBadge(observations[h.name])}</a>`).join("");
  const operations = operationRows().slice(0, 3).map(op => `<button class="overview-row" data-action="operation" data-args="${esc(JSON.stringify({host: op.host, id: op.id}))}">
    <i class="tile-icon">${icon("ops")}</i><span class="item-text"><b>${esc(operationName(op))}</b><small>${esc(op.host)} · ${esc(human(op.status))}</small></span><small>${esc(date(op.createdAt))}</small></button>`).join("");
  const link = (href, label) => `<a class="overview-link" href="#${href}">${label}${icon("arrow")}</a>`;
  return topology(nepods) + `<div class="summary">${statsHTML}</div><div class="overview-columns">
    ${panel("Серверы VPS", servers || '<p class="blank-row">Список серверов пуст.</p>', "", link("fleet", "Все серверы"))}
    ${panel("Последние операции", operations || '<p class="blank-row">Здесь появятся операции агентов.</p>', "", link("operations", "Журнал"))}</div>`;
}

function hostRoles(observation) {
  const items = observation?.status?.resources || [];
  const roles = [];
  if (items.some(r => r.ref.kind === "Nepod")) roles.push("Основной узел");
  if (items.some(r => r.ref.kind === "BackupRepository")) roles.push("Хранилище");
  return roles;
}
function inventoryRow(host) {
  const observation = observations[host.name];
  const description = [...hostRoles(observation), host.address].join(" · ");
  return `<a class="overview-row inventory-row" href="${esc(hostLink(host.name))}">
    <span class="tile-icon">${icon("hosts")}</span>
    <span class="item-text"><b class="mono">${esc(host.name)}</b><small>${esc(description)}</small></span>
    ${hostBadge(observation)}${icon("chevron")}</a>`;
}
function fleetView() {
  const body = hosts.length
    ? hosts.map(inventoryRow).join("")
    : `<p class="blank-row">${hostsLoaded ? "Инвентарь пуст. Добавьте первый VPS для подключения по SSH." : "Загрузка инвентаря…"}</p>`;
  return panel("Инвентарь", body);
}
function nepodView() {
  const list = resources("Nepod");
  if (!list.length)
    return panel(
      "Сервисы",
      empty(
        "Нет наблюдаемых nepod",
        "На опрошенных VPS сервисы пока не обнаружены. Если сервер недоступен, сначала восстановите связь.",
        button("+ Развернуть", "deploy", {}, "primary"),
      ),
    );
  return `<div class="cards">${list
    .map((r) => {
      const rt = r.runtime;
      return `<article class="panel service"><div class="service-head"><div><h3>${esc(r.ref.id)}</h3><p>${esc(r.host)}${r.serviceProfile ? " · " + (r.serviceProfile === "vaultwarden" ? "Vaultwarden" : "Docker-образ") : ""}</p></div>${badge(human(rt?.health === "healthy" ? "healthy" : rt?.state || "unknown"), rt?.health === "healthy" ? "ok" : rt?.health === "unhealthy" ? "bad" : "")}</div><dl class="details"><div><dt>Принято / применено</dt><dd>${r.generation} / ${r.appliedGeneration}</dd></div><div><dt>Состояние копий</dt><dd>${esc(human(r.protectionState))}</dd></div><div><dt>Расписание</dt><dd>${esc(r.schedule?.enabled ? r.schedule.every : "Не активно")}</dd></div><div><dt>Наблюдение контейнера</dt><dd>${esc(date(rt?.observedAt))}</dd></div></dl>${r.maintenance ? `<p class="warning-inline">Обслуживание: ${esc(r.maintenance.reason)}</p>` : ""}${issues(r.issues)}<div class="actions">${button("Настройки", "serviceSettings", { host: r.host, id: r.ref.id })}${backupButton(r)}${button("Запуск / остановка", "state", { host: r.host, id: r.ref.id })}${r.latestOperation ? button("Операция", "operation", { host: r.host, id: r.latestOperation.id }) : ""}</div></article>`;
    })
    .join("")}</div>`;
}
function backupView() {
  const list = resources("Nepod");
  let body = list.length
    ? `<div class="cards">${list.map((r) => `<article class="panel service"><div class="service-head"><div><h3>${esc(r.ref.id)}</h3><p>Основной VPS: ${esc(r.host)}</p></div>${badge(human(r.protectionState), r.protectionState === "protected" ? "ok" : "warn")}</div><dl class="details"><div><dt>Интервал</dt><dd>${esc(r.schedule?.every || "Не настроен")}</dd></div><div><dt>Следующая копия</dt><dd>${esc(date(r.schedule?.nextRunAt))}</dd></div></dl>${(r.protection || []).map((p) => `<div class="backup-dest"><div><strong>${esc(p.destinationID)}</strong><small>Возраст данных: ${esc(age(p.ageSeconds))}</small><small>${esc(p.errorCode || "Данные сняты: " + date(p.dataCapturedAt))}</small>${p.delivery?.nextAttemptAt ? `<small>Повтор доставки: ${esc(date(p.delivery.nextAttemptAt))}</small>` : ""}</div><div>${badge(p.fresh ? "Актуально" : p.snapshotID ? "Устарело" : "Нет копии", p.fresh ? "ok" : "warn")}${p.snapshotID ? `<div class="actions">${button("Проверить", "verify", { host: r.host, id: r.ref.id, destination: p.destinationID })}</div>` : ""}</div></div>`).join("") || '<p class="muted">Нет назначений. Откройте настройки nepod.</p>'}<p class="hint">Проверка восстановления: ${esc(date(r.lastVerifiedRestore?.updatedAt))}. Проверяются файлы копии. Для шаблона Vaultwarden также проверяются SQLite и запуск приложения.</p><div class="actions">${button("Расписание и назначения", "serviceSettings", { host: r.host, id: r.ref.id })}${backupButton(r)}</div></article>`).join("")}</div>`
    : panel(
        "Копии сервисов",
        empty(
          "Сначала разверните nepod",
          "После настройки назначений здесь появятся возраст копий и результаты доставки.",
          button("Развернуть", "deploy"),
        ),
      );
  body += `<div class="section-title"><h2>Хранилища и назначения</h2><div class="toolbar">${button("+ Хранилище на B/C", "repository")}${button("+ Назначение на A", "destination")}</div></div>`;
  const repos = resources("BackupRepository"),
    dests = resources("BackupDestination");
  body += panel(
    "Репозитории",
    repos.length
      ? `<div class="table-wrap"><table><thead><tr><th>РЕПОЗИТОРИЙ</th><th>СОСТОЯНИЕ</th><th>ЗАНЯТО / КВОТА</th><th></th></tr></thead><tbody>${repos.map((r) => `<tr><td><strong>${esc(r.ref.id)}</strong><small>${esc(r.host)}</small></td><td>${badge(human(r.runtime?.health || "unknown"), r.runtime?.health === "healthy" ? "ok" : "warn")}</td><td>${esc(bytes(r.storage?.usedBytes) + " / " + bytes(r.storage?.quotaBytes))}<small>На диске свободно: ${esc(bytes(r.storage?.freeBytes))}</small></td><td>${button("Конфигурация", "editRaw", { host: r.host, id: r.ref.id, kind: r.ref.kind })}</td></tr>`).join("")}</tbody></table></div>`
      : empty(
          "Хранилища пока не наблюдаются",
          "Подготовьте TLS и credentials на B/C, затем примените конфигурацию репозитория.",
          button("Настроить хранилище", "repository"),
        ),
  );
  body += panel(
    "Назначения на основном VPS",
    `<div class="service">${dests.length ? dests.map((r) => `<div class="backup-dest"><span><strong>${esc(r.ref.id)}</strong><small>${esc(r.host)} · generation ${r.generation} / ${r.appliedGeneration}</small></span>${button("Конфигурация", "editRaw", { host: r.host, id: r.ref.id, kind: r.ref.kind })}</div>`).join("") : '<p class="muted">Назначение связывает A с HTTPS-репозиторием B или C.</p>'}</div>`,
  );
  for (const h of hosts) {
    const s = observations[h.name]?.status?.staging;
    if (s)
      body += panel(
        "Staging · " + h.name,
        `<div class="service">${esc(bytes(s.bytes) + " / " + bytes(s.maxBytes))} · ${s.copies} / ${s.maxCopies} копий${s.errorCode ? `<p class="warning-inline">${esc(s.errorCode)} — недоставленные копии сохраняются, новые могут ожидать освобождения места.</p>` : ""}</div>`,
      );
  }
  return body;
}
function operationRows() {
  const map = new Map();
  for (const h of hosts) {
    const s = observations[h.name]?.status;
    for (const op of [
      ...(s?.operations || []),
      ...(s?.resources || []).map((r) => r.latestOperation).filter(Boolean),
    ])
      map.set(h.name + "/" + op.id, { ...op, host: h.name });
  }
  for (const row of records) {
    const op = row.response?.result;
    if (op?.operationID && !map.has(row.host.name + "/" + op.operationID))
      map.set(row.host.name + "/" + op.operationID, {
        id: op.operationID,
        host: row.host.name,
        type: row.request.method,
        status: "accepted",
        createdAt: row.createdAt,
      });
  }
  return [...map.values()].sort((a, b) =>
    String(b.createdAt).localeCompare(String(a.createdAt)),
  );
}
let operationFilter = "";
function operationsView() {
  const pending = records.filter((r) => r.unknown),
    failed = records.filter((r) => r.response?.error),
    all = operationRows(),
    ops = all.filter(op => !operationFilter || operationType(op) === operationFilter);
  const types = [...new Set(all.map(operationType).concat(operationFilter).filter(Boolean))].sort();
  const picker = types.length ? `<select id="operation-filter" aria-label="Тип операции"><option value="">Все операции</option>
    ${types.map(type => `<option value="${esc(type)}" ${type === operationFilter ? "selected" : ""}>${esc(operationNames[type] || type)}</option>`).join("")}</select>` : "";
  let body = pending.length
    ? panel(
        "Результат требует уточнения",
        pending
          .map(
            (r) =>
              `<div class="pending"><strong>${esc(r.host.name)} · ${esc(r.request.method)}</strong><p class="hint">${esc(r.host.user)}@${esc(r.host.address)}:${r.host.port}</p><p class="muted">Запрос сохранён. Ответ не подтверждён; повтор использует тот же ID и исходный сервер.</p><code>${esc(r.request.requestID)}</code><div class="toolbar">${button("Повторить тот же запрос", "retry", { id: r.request.requestID })}</div></div>`,
          )
          .join(""),
      )
    : "";
  if (failed.length)
    body += panel(
      "Отклонённые запросы",
      failed
        .map(
          (r) =>
            `<div class="pending"><strong>${esc(r.host.name)} · ${esc(r.request.method)}</strong><p class="warning-inline">${esc(human(r.response.error.code))}</p><code>${esc(r.request.requestID)}</code></div>`,
        )
        .join(""),
    );
  body += panel(
    "Журнал операций",
    ops.length
      ? `<div class="table-wrap"><table><thead><tr><th>ОПЕРАЦИЯ</th><th>VPS</th><th>СОСТОЯНИЕ</th><th>СОЗДАНА</th><th></th></tr></thead><tbody>${ops.map((op) => `<tr><td><strong>${esc(operationName(op))}</strong><small class="mono truncate">${esc(op.id)}</small></td><td>${esc(op.host)}</td><td>${badge(human(op.status), op.status === "completed" ? "ok" : op.status === "failed" ? "bad" : "")}<small>${esc(op.errorCode || op.execution?.phase || "")}</small></td><td>${esc(date(op.createdAt))}</td><td>${button("Шаги", "operation", { host: op.host, id: op.id })}</td></tr>`).join("")}</tbody></table></div>`
      : operationFilter ? '<p class="blank-row">Операций выбранного типа пока нет.</p>' : empty(
          "Операций пока нет",
          "Здесь появятся команды UI и текущие операции агентов. Старую операцию можно найти по ID.",
          button("Найти по ID", "findOperation"),
        ),
    "Активные и последние операции агентов + последние 200 запросов UI. «Принято» не означает «выполнено».",
    picker,
  );
  return body;
}
function readRoute() {
  const route = location.hash.slice(1);
  selectedHost = route.startsWith("hosts/") ? route.slice(6) : "";
  view = selectedHost ? "host" : Object.hasOwn(titles, route) ? route : "overview";
  render();
}
function render() {
  const detail = view === "host";
  const [title, subtitle, primary] = detail ? [selectedHost, "Сервер", ""] : titles[view];
  document.title = title + " · Union Deploy";
  $(".page-title").hidden = detail && hosts.some(h => h.name === selectedHost);
  $("#title").textContent = title;
  $("#crumb").textContent = title;
  $("#fleet-crumb").hidden = !detail;
  $("#subtitle").textContent = subtitle;
  $("#primary").textContent = primary;
  $("#primary").hidden = detail;
  $("#stats").hidden = detail || view === "overview" || view === "fleet";
  $("#import-resource").hidden = !hosts.length || !["nepods", "backups"].includes(view);
  document.querySelectorAll(".nav").forEach(n => {
    if (n.dataset.view === (detail ? "fleet" : view)) n.setAttribute("aria-current", "page");
    else n.removeAttribute("aria-current");
  });
  if (!$("#stats").hidden) stats();
  const previous = $("#view").dataset.page;
  const page = view + "/" + selectedHost;
  const keepJSON = previous === page && $("#observation-json")?.open;
  $("#view").dataset.page = page;
  $("#view").innerHTML = {
    overview: overviewView,
    host: hostPage,
    fleet: fleetView,
    nepods: nepodView,
    backups: backupView,
    operations: operationsView,
  }[view]();
  if (keepJSON && $("#observation-json")) $("#observation-json").open = true;
  if (previous !== page) window.scrollTo(0, 0);
}
async function refresh() {
  if (refreshing || !token) return;
  refreshing = true;
  $("#refresh").disabled = true;
  try {
    hosts = (await api("hosts")).hosts;
    hostsLoaded = true;
    render();
    await pollInstallations();
    const work = [...hosts];
    await Promise.all(
      Array.from({ length: Math.min(4, hosts.length) }, async () => {
        while (work.length) {
          const h = work.shift();
          try {
            observations[h.name] = await api(
              "hosts/" + encodeURIComponent(h.name) + "/status",
            );
          } catch (e) {
            observations[h.name] = {
              complete: false,
              errorCode: e.message,
              receivedAt: new Date().toISOString(),
            };
          }
          render();
        }
      }),
    );
    await loadHistory();
    render();
    warn(
      hosts.some((h) => !observations[h.name]?.complete)
        ? "Не все VPS доступны или полностью опрошены. Списки сервисов и копий могут быть неполными."
        : "",
    );
    $("#updated").textContent =
      "Обновлено " + new Date().toLocaleTimeString("ru-RU");
  } catch (e) {
    warn(e.message);
  } finally {
    refreshing = false;
    $("#refresh").disabled = false;
  }
}
async function loadHistory() {
  records = (await api("requests")).records;
  const confirmed = new Set(
    records.filter((r) => !r.unknown).map((r) => r.request.requestID),
  );
  for (const key of Object.keys(sessionStorage)) {
    if (
      key.startsWith("union-intent-") &&
      confirmed.has(sessionStorage.getItem(key))
    )
      sessionStorage.removeItem(key);
  }
}
function dialog(title, html, onSubmit) {
  activeOperation = null;
  $("#dialog-title").textContent = title;
  $("#dialog-body").innerHTML = html;
  const f = $("#dialog-body form");
  if (f)
    f.onsubmit = async (e) => {
      e.preventDefault();
      const submit = f.querySelector("[type=submit]");
      submit.disabled = true;
      try {
        await onSubmit(new FormData(f), f);
      } catch (error) {
        f.querySelector(".form-error").textContent = error.message;
      } finally {
        submit.disabled = false;
      }
    };
  if (!$("#dialog").open) $("#dialog").showModal();
}
function field(label, name, value = "", options = {}) {
  return `<label class="${options.wide ? "wide" : ""}">${esc(label)}<input name="${esc(name)}" value="${esc(value)}" ${options.required === false ? "" : "required"} ${options.disabled ? "disabled" : ""} type="${options.type || "text"}" ${options.min !== undefined ? `min="${options.min}"` : ""} ${options.max !== undefined ? `max="${options.max}"` : ""} autocomplete="off">${options.hint ? `<p class="hint">${esc(options.hint)}</p>` : ""}</label>`;
}
function hostSelect(selected, hint = "") {
  return `<label class="wide">VPS<select name="host" required>${hosts.map((h) => `<option value="${esc(h.name)}" ${h.name === selected ? "selected" : ""}>${esc(h.name + " · " + h.address)}</option>`).join("")}</select>${hint ? `<span class="hint">${esc(hint)}</span>` : ""}</label>`;
}
const form = (fields, label, note = "") =>
  `<form>${note ? `<div class="form-note">${note}</div>` : ""}<div class="form-grid">${fields}</div><p class="form-error" role="alert"></p><div class="form-actions"><button type="button" class="button" data-action="close">Отмена</button><button type="submit" class="button primary">${esc(label)}</button></div></form>`;
function requireHosts() {
  if (!hosts.length) throw Error("Сначала добавьте VPS в инвентарь.");
}
const get = (d, k) => String(d.get(k) || "").trim();
async function send(host, request) {
  // Keep only an opaque ID and a payload hash in this tab. A lost HTTP reply
  // must not turn another click/reload into a new backup or deployment request.
  const digest = await crypto.subtle.digest(
    "SHA-256",
    new TextEncoder().encode(JSON.stringify({ host, request })),
  );
  const key =
    "union-intent-" +
    Array.from(new Uint8Array(digest), (b) =>
      b.toString(16).padStart(2, "0"),
    ).join("");
  let requestID = sessionStorage.getItem(key);
  if (!requestID) {
    requestID = "ui-" + crypto.randomUUID();
    sessionStorage.setItem(key, requestID);
  }
  let row;
  try {
    row = await api("requests", {
      host,
      request: { apiVersion: "union/v1", requestID, ...request },
    });
  } catch (error) {
    throw Error(
      error.message +
        " Результат команды может быть неизвестен. Повтор неизменённой формы использует тот же ID; проверьте «Операции».",
    );
  }
  if (!row.unknown) sessionStorage.removeItem(key);
  await loadHistory().catch(() => {});
  render();
  if (row.unknown) {
    message(
      "Результат неизвестен. Сохранённый запрос доступен для безопасного повтора в «Операциях».",
    );
  } else if (row.response?.error) throw Error(human(row.response.error.code));
  else message("Команда принята. Ход выполнения — в «Операциях».");
  $("#dialog").close();
  refresh();
  return row;
}
function createHost() {
  dialog(
    "Подключить VPS",
    form(
      field("Имя", "name", "", { hint: "Например, vps-a" }) +
        field("IP или DNS", "address") +
        field("SSH-пользователь", "user", "root") +
        field("SSH-порт", "port", "22", {
          type: "number",
          min: 1,
          max: 65535,
        }) +
        field("SSH-ключ — абсолютный путь", "identityFile", "", {
          wide: true,
        }) +
        field("known_hosts — абсолютный путь", "knownHostsFile", "", {
          wide: true,
        }) +
        '<label class="wide check"><input type="checkbox" name="installAgent" checked>Установить и настроить агент автоматически</label>',
      "Добавить VPS",
      "Автоустановка: Ubuntu amd64, SSH под root. UI установит недостающий Docker и агент, включит автозапуск. Сверьте fingerprint и заранее добавьте его в known_hosts. Снимите флажок, чтобы только сохранить сервер.",
    ),
    async (d) => {
      const result = await api("hosts", {
        installAgent: d.has("installAgent"),
        name: get(d, "name"),
        address: get(d, "address"),
        user: get(d, "user"),
        port: Number(d.get("port")),
        identityFile: get(d, "identityFile"),
        knownHostsFile: get(d, "knownHostsFile"),
      });
      $("#dialog").close();
      message(result.installationError ? "VPS сохранён. " + human(result.installationError) : result.installation ? "VPS добавлен. Установка выполняется в фоне." : "VPS добавлен. Проверяю соединение.");
      hosts = (await api("hosts")).hosts;
      location.hash = "hosts/" + encodeURIComponent(result.name);
      await pollInstallations();
      render();
      refresh();
    },
  );
}
async function saved(h, id, kind = "Nepod") {
  const config = await api(
      "config?" + new URLSearchParams({ host: h, id, kind }),
    ),
    current = resource(h, id, kind);
  if (!current || config.generation !== current.generation)
    throw Error(
      "Конфигурация изменилась вне UI. Обновите состояние и импортируйте актуальный YAML/JSON; старые настройки не будут перезаписаны.",
    );
  return config;
}
function destinationChecks(h, selected = []) {
  const available = resources("BackupDestination").filter((r) => r.host === h);
  return `<label>Независимые назначения на этом VPS</label>${[...new Set([...available.map((r) => r.ref.id), ...selected])].map((id) => `<label class="check"><input type="checkbox" name="destination" value="${esc(id)}" ${selected.includes(id) ? "checked" : ""}>${esc(id)}</label>`).join("") || '<p class="hint">Назначений пока нет. Создайте их в разделе «Резервные копии» для автономного расписания. Без них доступны ручные локальные бэкапы.</p>'}`;
}
function deploy() {
  dialog("Развернуть сервис", `<div class="deploy-options">
    <button class="deploy-option" data-action="dockerImage"><strong>Docker-образ</strong><small>Свой HTTP-сервис из реестра контейнеров</small></button>
    <button class="deploy-option" data-action="vault"><strong>Vaultwarden</strong><small>Шаблон с настройками регистрации и проверкой SQLite при восстановлении</small></button>
  </div>`);
}
function backupButton(r) {
  if (r.volumeCount === 0 || (r.serviceProfile === "docker" && !observations[r.host]?.status?.dockerProfileEnabled)) return "";
  return button("Бэкап сейчас", "backup", {host: r.host, id: r.ref.id});
}
function isVaultImage(image) {
  return /^(?:(?:index\.)?docker\.io\/)?vaultwarden\/server(?:[:@]|$)/.test(image || "");
}
async function serviceSettings(a) {
  const config = await saved(a.host, a.id);
  const spec = config.resource.spec;
  if (!spec.profile && isVaultImage(spec.container.image)) return vault(a, config);
  return dockerImage(a, config);
}
function backupFields(host, policy) {
  return `<label class="wide check"><input type="checkbox" name="backup" ${policy ? "checked" : ""}>Автономные бэкапы</label>` +
    field("Интервал", "every", policy?.every || "30m", {required:false, hint:"Например, 30m или 1h."}) +
    `<div class="wide" id="destinations">${destinationChecks(host, policy?.destinations)}</div>`;
}
function setBackupPolicy(doc, d) {
  if (!d.has("backup")) { delete doc.spec.backup; return; }
  const destinations = d.getAll("destination");
  if (!destinations.length) throw Error("Выберите хотя бы одно назначение для резервных копий.");
  if (!doc.spec.data?.length) throw Error("Для резервных копий нужен хотя бы один том.");
  doc.spec.backup = {method:"stop-and-copy", every:get(d, "every"), destinations};
}
function jsonMapField(label, name, value) {
  return `<label class="wide">${esc(label)}<textarea name="${name}" rows="2" placeholder='{"KEY": "value"}' spellcheck="false">${value && Object.keys(value).length ? esc(JSON.stringify(value, null, 2)) : ""}</textarea></label>`;
}
function readMap(d, name) {
  try {
    const value = JSON.parse(get(d, name) || "{}");
    if (value && typeof value === "object" && !Array.isArray(value) && Object.values(value).every(v => typeof v === "string")) return value;
  } catch {}
  throw Error("Для переменных и ссылок на секреты используйте JSON-объект со строковыми значениями.");
}
function dockerImage(a = {}, config = null) {
  requireHosts();
  const base = config?.resource, host = a.host || hosts[0].name, container = base?.spec.container;
  const port = container?.ports[0];
  const healthURL = container && new URL(container.healthcheck.url);
  const health = healthURL && port.hostIP === healthURL.hostname.replace(/^\[|\]$/g, "") &&
    healthURL.protocol === "http:" && port.hostPort === Number(healthURL.port || 80)
    ? healthURL.pathname : container?.healthcheck.url || "/";
  const volumes = (container?.mounts || []).map(m => m.data + "=" + m.target).join("\n");
  const fields = (base ? field("VPS", "host", host, {disabled:true}) : hostSelect(host)) +
    field("ID сервиса", "id", a.id, {disabled:!!base}) +
    field("Docker-образ", "image", container?.image, {wide:true,hint:"Имя из реестра с digest в формате образ@sha256:…"}) +
    field("Порт на VPS", "port", port?.hostPort || 8080, {type:"number",min:1,max:65535}) +
    field("Порт контейнера", "containerPort", port?.containerPort || 80, {type:"number",min:1,max:65535}) +
    field("Проверка доступности", "health", health, {wide:true,hint:"HTTP-путь, например /health, или полный URL на объявленном loopback-порту."}) +
    `<label class="wide">Тома данных<textarea name="volumes" rows="2" placeholder="uploads=/app/uploads" ${base ? "readonly" : ""}>${esc(volumes)}</textarea><span class="hint">${base ? "Тома закреплены при создании сервиса." : "По одному тому на строку: имя=путь в контейнере. Для сервиса без томов оставьте поле пустым."}</span></label>` +
    jsonMapField("Переменные окружения (JSON)", "environment", container?.environment) +
    jsonMapField("Ссылки на секреты VPS (JSON)", "secrets", container?.secrets) +
    '<p class="wide hint" id="agent-profile-note"></p>' + backupFields(host, base?.spec.backup);
  dialog(base ? "Настройки · " + a.id : "Развернуть Docker-образ", form(fields, base ? "Сохранить изменения" : "Развернуть"), async d => {
    const target = base ? host : get(d, "host");
    const modern = observations[target]?.status?.dockerProfileEnabled;
    const doc = base ? structuredClone(base) : {apiVersion:"union/v1",kind:"Nepod",metadata:{id:get(d,"id")},spec:{state:"running",container:{},data:[]}};
    const c = doc.spec.container;
    c.image = get(d,"image");
    if (!/@sha256:[0-9a-f]{64}$/.test(c.image)) throw Error("Укажите полный SHA-256 digest Docker-образа.");
    if (!base) {
      c.mounts = get(d,"volumes").split(/\r?\n/).filter(line => line.trim()).map(line => {
        const cut = line.indexOf("=");
        if (cut < 1) throw Error("Укажите том в формате имя=/путь.");
        return {data:line.slice(0,cut).trim(), target:line.slice(cut+1).trim()};
      });
      doc.spec.data = c.mounts.map(m => ({id:m.data}));
    }
    if (modern) doc.spec.profile = "docker";
    else if (!doc.spec.data?.length || d.has("backup") || isVaultImage(c.image) || doc.spec.profile) {
      throw Error("Для этой конфигурации обновите агент на VPS до сборки с поддержкой профиля Docker.");
    }
    const binding = {hostIP:port?.hostIP || "127.0.0.1", hostPort:Number(d.get("port")), containerPort:Number(d.get("containerPort"))};
    c.ports = [binding, ...(container?.ports.slice(1) || [])];
    const health = get(d,"health");
    c.healthcheck = {type:"http",timeout:container?.healthcheck.timeout || "5s",url:health.startsWith("/") ? "http://" + (binding.hostIP.includes(":") ? "[" + binding.hostIP + "]" : binding.hostIP) + ":" + binding.hostPort + health : health};
    c.environment = readMap(d,"environment");
    c.secrets = readMap(d,"secrets");
    setBackupPolicy(doc,d);
    const validated = await api("validate", {document:JSON.stringify(doc)});
    await send(target, {method:"apply", expectedGeneration:config?.generation || 0, resource:validated});
  });
  const select = $("#dialog-body select[name=host]");
  function updateHost(target) {
    const note = $("#agent-profile-note");
    note.hidden = !!observations[target]?.status?.dockerProfileEnabled;
    note.textContent = "Для сервиса без томов и резервного копирования Docker-образа требуется обновлённый агент. На прежней версии доступен деплой с томом.";
  }
  updateHost(host);
  if (select) select.onchange = () => {
    $("#destinations").innerHTML = destinationChecks(select.value);
    updateHost(select.value);
  };
}
function vault(a = {}, config = null) {
  requireHosts();
  const base = config?.resource;
  const h = a.host || hosts[0].name,
    domain = base?.spec.container.environment?.DOMAIN || "";
  const schedule = base?.spec.backup;
  const fields =
    (base ? field("VPS", "host", h, {disabled: true}) : hostSelect(h, "Сервер, на котором агент запустит Vaultwarden и разместит его данные.")) +
    field("ID сервиса", "id", a.id || "vault", {disabled: !!base, hint: "Уникальное имя на этом VPS. До 64 строчных латинских букв и цифр, внутри допускается дефис."}) +
    field("Публичный URL", "domain", domain, {type:"url", hint: "HTTPS-адрес для клиентов и ссылок, например https://vault.example.org. DNS и обратный прокси настраиваются отдельно."}) +
    (!base ? field("Порт на VPS", "port", "8080", {type:"number", min:1, max:65535, hint:"Свободный порт на 127.0.0.1. На него обратный прокси направляет запросы к порту 80 контейнера."}) +
      field("ID секрета администратора", "admin", "vault-admin-token", {hint:"Имя файла с токеном для /admin. Заранее поместите файл в /var/lib/union-agent/secrets/ с правами 0600."}) +
      field("Docker-образ", "image", IMAGE, {wide:true, hint:"Образ vaultwarden/server с SHA-256 digest. Он фиксирует точную сборку для запуска."}) : "") +
    `<div class="wide"><label class="check"><input type="checkbox" name="signups" ${base?.spec.container.environment?.SIGNUPS_ALLOWED === "true" ? "checked" : ""}>Разрешить регистрацию</label><p class="hint">Открывает самостоятельную регистрацию новых пользователей. Владельцы восстановленных аккаунтов могут войти и при выключенной регистрации.</p></div>` +
    (!base ? `<label class="wide">Начальные данные из бэкапа<input type="file" name="archive" accept=".tar.gz,.tgz,application/gzip"><span class="hint">Необязательно. Выберите tar.gz до 512 МиБ с каталогом данных и db.sqlite3. Без файла сервис начнёт с пустого хранилища.</span><span id="vault-import-note" class="hint"></span></label>` : "") +
    `<div class="wide"><label class="check"><input type="checkbox" name="backup" ${schedule ? "checked" : ""}>Автономные бэкапы</label><p class="hint">Агент по расписанию ненадолго останавливает сервис, копирует данные и запускает его снова.</p></div>
    <div id="vault-schedule" class="wide" ${schedule ? "" : "hidden"}>` +
    field("Интервал", "every", schedule?.every || "30m", {required:false, hint:"Как часто делать копию, от 1m до 168h. Например, 6h означает каждые шесть часов."}) +
    `<div id="destinations">${destinationChecks(h,schedule?.destinations)}</div><p class="hint">Выберите хотя бы одно назначение для доставки автоматических копий.</p></div>`;
  dialog(base ? "Настройки · " + a.id : "Развернуть Vaultwarden",
    form(fields, base ? "Сохранить изменения" : "Развернуть"),
    async (d, f) => {
      const host = base ? h : get(d, "host"),
        id = base ? a.id : get(d, "id"),
        domain = get(d, "domain");
      const url = new URL(domain);
      if (url.protocol !== "https:" || url.username || url.password)
        throw Error("Укажите публичный HTTPS URL без логина и пароля.");
      let doc = base
        ? structuredClone(base)
        : {
            apiVersion: "union/v1",
            kind: "Nepod",
            metadata: { id },
            spec: {
              state: "running",
              container: {
                image: get(d, "image"),
                mounts: [{ data: "vault-data", target: "/data" }],
                ports: [
                  {
                    hostIP: "127.0.0.1",
                    hostPort: Number(d.get("port")),
                    containerPort: 80,
                  },
                ],
                environment: {},
                secrets: { ADMIN_TOKEN: get(d, "admin") },
                healthcheck: {
                  type: "http",
                  url: "http://127.0.0.1:" + d.get("port") + "/alive",
                  timeout: "5s",
                },
              },
              data: [{ id: "vault-data" }],
            },
          };
      doc.spec.container.environment = {
        ...doc.spec.container.environment,
        DOMAIN: domain,
        SIGNUPS_ALLOWED: d.has("signups") ? "true" : "false",
      };
      if (!isVaultImage(doc.spec.container.image)) throw Error("Для шаблона Vaultwarden укажите образ vaultwarden/server с digest. Другие образы доступны в разделе «Docker-образ».");
      setBackupPolicy(doc, d);
      const archive = d.get("archive");
      if (archive?.name) {
        if (!archive.size) throw Error("Выбран пустой файл.");
        if (archive.size > 512 * 1024 * 1024) throw Error(human("vault_import_size"));
        if (!observations[host]?.status?.vaultImportEnabled) throw Error("Для импорта обновите агент на выбранном VPS.");
        if (resource(host,id)) throw Error("Этот ID уже занят. Для импорта укажите ID нового сервиса.");
        await api("validate", {document:JSON.stringify(doc)});
        const modal = $("#dialog");
        const controller = new AbortController();
        const abort = () => controller.abort();
        modal.addEventListener("close", abort, {once:true});
        const submit = f.querySelector("[type=submit]");
        try {
          if (!f.isConnected || !modal.open) return;
          submit.textContent = "Передача и проверка…";
          const response = await fetch("/api/hosts/" + encodeURIComponent(host) + "/vault-import/" + encodeURIComponent(id), {
            method:"POST", headers:{Authorization:"Bearer " + token, "Content-Type":"application/gzip"}, body:archive, signal:controller.signal,
          });
          const result = await response.json();
          if (!response.ok) throw Error(human(result.error));
          if (!/^[a-f0-9]{64}$/.test(result.digest)) throw Error(human("vault_import_failed"));
          doc.spec.initialBackup = result.digest;
          if (!f.isConnected || !modal.open || controller.signal.aborted) return;
        } finally {
          modal.removeEventListener("close", abort);
          submit.textContent = "Развернуть";
        }
      }
      await send(host, {
        method: "apply",
        expectedGeneration: config?.generation || 0,
        resource: doc,
      });
    },
  );
  const body = $("#dialog-body");
  body.querySelector("form").classList.add("vault-form");
  body.querySelector("[name=backup]").onchange = e => { $("#vault-schedule").hidden = !e.target.checked; };
  function updateImport(host) {
    const note = $("#vault-import-note");
    if (note) note.textContent = observations[host]?.status?.vaultImportEnabled ? "" : "Для импорта требуется подключённый агент с поддержкой загрузки архивов.";
  }
  updateImport(h);
  const select = body.querySelector("select[name=host]");
  if (select) select.onchange = () => {
    $("#destinations").innerHTML = destinationChecks(select.value);
    updateImport(select.value);
  };
}
function repository() {
  requireHosts();
  dialog(
    "Хранилище резервных копий",
    form(
      hostSelect() +
        field("ID репозитория", "id", "vault") +
        field("Порт TLS", "port", "8443", {
          type: "number",
          min: 1,
          max: 65535,
        }) +
        field("Квота, GiB", "quota", "10", {
          type: "number",
          min: 1,
          max: 65536,
        }) +
        field("Secret ID сертификата", "cert", "backup-tls-cert") +
        field("Secret ID TLS-ключа", "key", "backup-tls-key") +
        field("Secret ID htpasswd", "auth", "backup-auth"),
      "Создать хранилище",
      "Выберите B или C. Подготовьте TLS certificate/key и htpasswd на этом VPS. Сертификат должен соответствовать DNS имени, по которому A подключится к хранилищу. Доступ A будет append-only.",
    ),
    async (d) =>
      send(get(d, "host"), {
        method: "apply",
        expectedGeneration: 0,
        resource: {
          apiVersion: "union/v1",
          kind: "BackupRepository",
          metadata: { id: get(d, "id") },
          spec: {
            listen: "0.0.0.0:" + get(d, "port"),
            quotaBytes: Number(d.get("quota")) * 1073741824,
            appendOnly: true,
            tlsCertSecret: get(d, "cert"),
            tlsKeySecret: get(d, "key"),
            htpasswdSecret: get(d, "auth"),
          },
        },
      }),
  );
}
function destination() {
  requireHosts();
  dialog(
    "Назначение бэкапов на A",
    form(
      hostSelect() +
        field("ID назначения", "id", "backup-b") +
        field("HTTPS URL репозитория", "url", "", {
          hint: "https://backup-b.example.com:8443/vault",
        }) +
        field("Secret ID доверенного CA", "ca", "backup-b-ca") +
        field("Secret ID имени пользователя", "user", "backup-b-user") +
        field("Secret ID пароля HTTPS", "password", "backup-b-password") +
        field("Secret ID ключа restic", "key", "backup-b-key"),
      "Добавить назначение",
      "Выберите основной VPS A. На нём должны быть CA, credentials HTTPS и отдельный ключ шифрования restic. После создания выберите это назначение в настройках сервиса.",
    ),
    async (d) =>
      send(get(d, "host"), {
        method: "apply",
        expectedGeneration: 0,
        resource: {
          apiVersion: "union/v1",
          kind: "BackupDestination",
          metadata: { id: get(d, "id") },
          spec: {
            url: get(d, "url"),
            caCertSecret: get(d, "ca"),
            usernameSecret: get(d, "user"),
            passwordSecret: get(d, "password"),
            repositoryKeySecret: get(d, "key"),
          },
        },
      }),
  );
}
function confirmAction(title, text, action, label = "Подтвердить") {
  dialog(title, form("", label, esc(text)), async () => action());
}
async function toggleState(a) {
  const c = await saved(a.host, a.id),
    doc = structuredClone(c.resource);
  doc.spec.state = doc.spec.state === "running" ? "suspended" : "running";
  confirmAction(
    doc.spec.state === "suspended"
      ? "Остановить " + a.id + "?"
      : "Запустить " + a.id + "?",
    doc.spec.state === "suspended"
      ? "Сервис будет недоступен. Данные сохранятся, автоматические бэкапы приостановятся."
      : "Агент приведёт контейнер к работающему состоянию.",
    () =>
      send(a.host, {
        method: "apply",
        expectedGeneration: c.generation,
        resource: doc,
      }),
  );
}
function backup(a) {
  const r = resource(a.host, a.id);
  if (!r) throw Error("Сначала обновите состояние.");
  confirmAction(
    "Создать бэкап · " + a.id,
    "На время копирования томов агент остановит контейнер. После создания копии агент восстановит работу и отправит её в настроенные назначения.",
    () =>
      send(a.host, {
        method: "backup.run",
        expectedGeneration: r.generation,
        target: r.ref,
      }),
    "Создать бэкап",
  );
}
function verify(a) {
  const r = resource(a.host, a.id),
    p = r?.protection?.find((p) => p.destinationID === a.destination),
    dest = resource(a.host, a.destination, "BackupDestination");
  if (!p?.snapshotID || !dest)
    throw Error("Сначала обновите сведения о копиях и назначениях.");
  confirmAction(
    "Проверить восстановление",
    "Агент восстановит тома в отдельный каталог и сверит их с манифестом. Для копии Vaultwarden он также проверит SQLite и запустит изолированный контейнер.",
    () =>
      send(a.host, {
        method: "restore.verify",
        expectedGeneration: r.generation,
        target: r.ref,
        destinationID: a.destination,
        destinationGeneration: dest.generation,
        snapshotID: p.snapshotID,
      }),
    "Проверить",
  );
}
async function operation(a) {
  dialog("Операция", `<p class="muted">Загружаю шаги…</p>`);
  activeOperation = a;
  await loadOperation();
}
let loadingOperation = false;
async function loadOperation() {
  const a = activeOperation;
  if (!a || !$("#dialog").open || loadingOperation) return;
  loadingOperation = true;
  try {
    const response = await api("read", {
      host: a.host,
      request: {
        apiVersion: "union/v1",
        method: "operation.get",
        operationID: a.id,
      },
    });
    if (activeOperation !== a || !$("#dialog").open) return;
    if (response.error) throw Error(human(response.error.code));
    const v = response.result;
    $("#dialog-body").innerHTML =
      `<p class="mono">${esc(a.host)} / ${esc(a.id)}</p><div class="actions">${badge(human(v.status), v.status === "completed" ? "ok" : v.status === "failed" ? "bad" : "")}${button("Обновить шаги", "refreshOperation")}</div>${v.errorCode ? `<p class="warning-inline">${esc(human(v.errorCode))}</p>` : ""}${v.execution?.errorCode ? `<p class="warning-inline">${esc(human(v.execution.errorCode))}</p>` : ""}<div class="journal">${(v.steps || []).map((s) => `<div><strong>${esc(s.name)}</strong> · ${esc(human(s.status))}<small>${esc(date(s.recordedAt))} · попытка ${s.attempt}</small>${s.errorCode ? `<small>${esc(s.errorCode)}</small>` : ""}</div>`).join("") || '<p class="muted">Шагов пока нет.</p>'}</div>${v.stepsTruncated ? '<p class="hint">Показаны последние 200 событий.</p>' : ""}<details><summary>Полный ответ агента</summary><pre>${esc(JSON.stringify(v, null, 2))}</pre></details>`;
  } catch (e) {
    if (activeOperation === a) $("#dialog-body").textContent = e.message;
  } finally {
    loadingOperation = false;
  }
}
function findOperation() {
  requireHosts();
  dialog(
    "Найти операцию",
    form(
      hostSelect() + field("ID операции", "id", "", { wide: true }),
      "Открыть",
    ),
    async (d) => operation({ host: get(d, "host"), id: get(d, "id") }),
  );
}
async function editRaw(a = {}) {
  requireHosts();
  let doc = "";
  if (a.id) {
    try {
      doc = JSON.stringify(
        (await saved(a.host, a.id, a.kind)).resource,
        null,
        2,
      );
    } catch (e) {
      message(e.message);
    }
  }
  dialog(
    "Импорт конфигурации",
    form(
      hostSelect(a.host) +
        `<label class="wide">YAML или JSON<input type="file" id="import-file" accept=".yaml,.yml,.json"><textarea name="document" required spellcheck="false">${esc(doc)}</textarea><p class="hint">Используйте полный актуальный документ. Значения секретов не вставляйте: укажите secret references.</p></label>`,
      "Проверить и просмотреть",
      "Выберите VPS и загрузите файл или вставьте описание сервиса Nepod, хранилища или назначения бэкапов. После проверки вы увидите документ и сможете применить его на выбранном VPS.",
    ),
    async (d) => {
      const document = await api("validate", { document: get(d, "document") }),
        h = get(d, "host"),
        current = resource(h, document.metadata.id, document.kind),
        g = current?.generation || 0;
      dialog(
        "Применить конфигурацию?",
        form(
          `<div class="wide"><p><strong>${esc(h)} · ${esc(document.kind)} / ${esc(document.metadata.id)}</strong></p><p class="hint">Ожидаемая generation: ${g}. Конкурирующее изменение будет отклонено агентом.</p><pre>${esc(JSON.stringify(document, null, 2))}</pre></div>`,
          "Применить",
        ),
        async () =>
          send(h, {
            method: "apply",
            expectedGeneration: g,
            resource: document,
          }),
      );
    },
  );
  $("#import-file").onchange = async (e) => {
    const f = e.target.files[0];
    if (f) {
      if (f.size > 900000) {
        message("Документ слишком большой.");
        return;
      }
      $("#dialog textarea").value = await f.text();
    }
  };
}
function detailField(label, value, tone) {
  return `<div><dt>${esc(label)}</dt><dd>${tone === undefined ? esc(value ?? "—") : badge(value, tone)}</dd></div>`;
}
function copyableField(label, value) {
  if (!value) return detailField(label, value || "—");
  return `<div><dt>${esc(label)}</dt><dd>
    <button type="button" class="copy-value" title="Копировать" aria-label="${esc("Копировать " + label + ": " + value)}">
      <span class="copy-text">${esc(value)}</span>
      ${icon("copy")}
    </button></dd></div>`;
}
async function copyConnectionValue(event) {
  const button = event.target.closest(".copy-value");
  if (!button) return;
  const feedback = button.closest(".host-connect").querySelector(".copy-feedback");
  const text = button.querySelector(".copy-text");
  try {
    await navigator.clipboard.writeText(text.textContent);
    feedback.textContent = "Скопировано";
  } catch {
    const selection = window.getSelection();
    const range = document.createRange();
    range.selectNodeContents(text);
    selection.removeAllRanges();
    selection.addRange(range);
    feedback.textContent = "Браузер ограничил копирование. Значение выделено для копирования вручную.";
  }
}
function sshCommand(host) {
  // OpenSSH parses the -o value again after the shell has removed its quotes.
  const knownHosts = `UserKnownHostsFile="${host.knownHostsFile}"`;
  const argv = ["ssh", "-F", "/dev/null", "-i", host.identityFile, "-p", String(host.port),
    "-o", "IdentitiesOnly=yes", "-o", "StrictHostKeyChecking=yes", "-o", knownHosts,
    "--", `${host.user}@${host.address}`];
  return argv.map(arg => /^[A-Za-z0-9_@%+=:,./-]+$/.test(arg)
    ? arg : "'" + arg.replaceAll("'", "'\"'\"'") + "'").join(" ");
}
function hostSection(title, glyph, body, tag = "") {
  return `<section class="panel host-section"><div class="panel-head"><h2>${icon(glyph)}${esc(title)}</h2>${tag}</div>${body}</section>`;
}
function hostConnection(h) {
  const numeric = h.address.includes(":") || /^\d+\.\d+\.\d+\.\d+$/.test(h.address);
  const fields = [[numeric ? "IP-адрес" : "DNS-имя", h.address], ["Пользователь", h.user],
    ["SSH-ключ", h.identityFile], ["known_hosts", h.knownHostsFile]];
  return hostSection("Подключение по SSH", "terminal", `<div class="host-connect">
    <button class="copy-value ssh-command" aria-label="Скопировать SSH-команду">
      <span class="command-head"><b>SSH-команда</b><span>${icon("copy")} Копировать</span></span>
      <code class="copy-text">${esc(sshCommand(h))}</code></button>
    <dl class="host-fields">${fields.map(([label, value]) => copyableField(label, value)).join("")}</dl>
    <p class="copy-feedback" role="status"></p></div>`);
}
function hostPage() {
  const h = hosts.find(item => item.name === selectedHost);
  if (!h) return panel(hostsLoaded ? "Сервер не найден" : "Загрузка сервера", '<div class="service"><a href="#fleet">← Все серверы</a></div>');
  const observation = observations[h.name];
  const status = observation?.status;
  const info = status?.host;
  const job = installations.find(item => item.host.name === h.name);
  const role = hostRoles(observation).join(" · ") || "Сервер VPS";
  let coverage = "Ожидаем опроса", tone = "";
  if (observation) {
    coverage = observation.complete ? "Полный ответ" : observation.reachable ? "Неполный ответ" : "Ответ не получен";
    tone = observation.complete ? "ok" : "bad";
  }
  const metrics = [
    ["Платформа", info && `${info.os} / ${info.architecture}`],
    ["Процессоры", info && `${info.cpus} vCPU`],
    ["Доступно / всего RAM", info && `${bytes(info.memoryAvailableBytes)} / ${bytes(info.memoryTotalBytes)}`],
    ["Свободно на диске агента", bytes(info?.stateFreeBytes)],
  ];
  const fields = [["Последний опрос", date(observation?.receivedAt)], ["Результат опроса", coverage, tone]];
  if (observation?.errorCode) fields.push(["Ошибка", human(observation.errorCode), "bad"]);
  if (observation?.complete) fields.push(["Сервисы Nepod", (status?.resources || []).filter(r => r.ref.kind === "Nepod").length]);
  if (status?.stats) fields.push(
    ["Управляемые ресурсы", status.stats.resources], ["Расписания", status.stats.schedules],
    ["Операции", `${status.stats.running} выполняется · ${status.stats.queued} в очереди`]);
  if (status?.staging) fields.push(["Локальные копии", `${status.staging.copies} шт. · ${bytes(status.staging.bytes)}`]);
  const json = observation ? `<details id="observation-json"><summary>Полный результат опроса (JSON)</summary><pre>${esc(JSON.stringify(observation, null, 2))}</pre></details>` : "";
  return `<div class="host-card"><div class="host-toolbar"><a href="#fleet">← Все серверы</a>
    ${button("Действия с VPS", "hostActions", {host:h.name})}</div>
    <section class="hero host-banner"><div class="host-ident">${tower(true)}<div>
      <small>${esc(role)}</small><h1>${esc(h.name)}</h1><code>${esc(h.user)}@${esc(h.address)} · SSH ${esc(h.port)}</code></div>
      ${badge(coverage, tone)}</div><dl class="host-hardware">${metrics.map(([k,v])=>detailField(k,v)).join("")}</dl></section>
    <div class="host-layout">${hostConnection(h)}${agentPanel(h.name, observation, job)}</div>
    ${hostSection("Состояние сервера", "ops", `<dl class="host-observations">${fields.map(f=>detailField(...f)).join("")}</dl>${json}`)}</div>`;
}
function jobActive(job) {
  return job?.status === "running" || job?.status === "queued";
}
function hostActions({host}) {
  const job = installations.find(item => item.host.name === host);
  dialog("Действия с " + host, jobActive(job) ? "<p>Удаление доступно после завершения установки.</p>" :
    `<div class="host-actions">${button("Удалить агента с VPS", "uninstall", {host}, "danger")}
    ${button("Удалить сервер из приложения", "removeHost", {host}, "danger")}</div>`);
}
function agentPanel(host, observation, job) {
  if (jobActive(job)) {
    const tag = job.status === "running" ? badge("Идёт установка", "active") : badge("В очереди");
    return hostSection("Агент", "layers", installationContent(job), tag);
  }
  const failed = job && ["failed", "interrupted"].includes(job.status);
  const status = observation?.status;
  const waiting = !observation || (job?.status === "completed" && Date.parse(observation.receivedAt) < Date.parse(job.updatedAt));
  let content, tag = "";
  if (waiting) {
    content = '<p class="host-message">Проверяем состояние агента…</p>';
  } else if (status) {
    tag = badge("На связи", "ok");
    const flags = [["Управление контейнерами", status.runtimeEnabled], ["Выполнение операций", status.executorEnabled],
      ["Выполнение расписаний", status.schedulerEnabled]];
    const fields = flags.map(([name, value]) => detailField(name, value == null ? "—" : value ? "Включено" : "Отключено", value ? "ok" : ""));
    content = `<dl class="host-fields">${detailField("Версия агента", status.agentVersion)}${fields.join("")}
      ${detailField("Время ответа агента", date(status.observedAt))}</dl>`;
  } else if (observation.reachable) {
    content = `<p class="host-message">${badge("Служба не вернула сведения о состоянии", "bad")}</p>`;
  } else {
    const missing = observation.errorCode === "agent_not_installed";
    const text = missing ? human("agent_not_installed") : "Не удалось проверить наличие агента. Проверьте подключение по SSH.";
    const install = !failed && (missing || !job) ? button("Установить агент", "installAgent", {
      host, reinstallMissing: missing && job?.status === "completed",
    }, "primary") : "";
    content = `<div class="host-message">${badge(text, "bad")}${install}</div>`;
  }
  if (failed) {
    content += installationContent(job) + `<div class="host-message">${badge(human(job.errorCode || job.status), "bad")}
      ${button("Повторить установку", "retryInstall", {host})}</div>`;
    tag = badge(job.status === "interrupted" ? "Установка прервана" : "Ошибка установки", "bad");
  } else if (job?.status === "completed" && (waiting || status)) {
    tag = badge("Установка завершена", "ok");
    if (job.warning) content += `<p class="host-message">${badge(human(job.warning), "warn")}</p>`;
  }
  return hostSection("Агент", "layers", content, tag);
}
const installSteps = {
  preflight: "Проверка SSH и платформы",
  bundle: "Проверка пакета агента",
  docker: "Подготовка Docker",
  upload: "Передача пакета",
  install: "Установка службы systemd",
  verify: "Проверка API и окружения",
};
function installationContent(job) {
  const steps = job.steps || [];
  const done = steps.filter(s => s.status === "completed" || s.status === "skipped").length;
  const tones = {completed:"ok", running:"active", failed:"bad", interrupted:"bad"};
  const labels = {completed:"Готово", pending:"В очереди"};
  const rows = steps.map(s => `<li${s.status === "running" ? ' aria-current="step"' : ""}>
    <span>${esc(installSteps[s.name] || s.name)}</span>${badge(labels[s.status] || human(s.status), tones[s.status])}</li>`).join("");
  return `<div class="installation"><div class="install-summary"><strong>Выполнено ${done} из ${steps.length} шагов</strong><small>Попытка ${esc(job.attempt)}</small></div>
    ${steps.length ? `<progress value="${done}" max="${steps.length}" aria-label="Выполненные шаги установки"></progress><ol class="install-steps">${rows}</ol>` : ""}
    ${job.warning ? badge(human(job.warning), "warn") : ""}<small>Обновлено ${esc(date(job.updatedAt))}</small></div>`;
}
async function pollInstallations() {
  if (pollingInstallations || !token) return;
  pollingInstallations = true;
  try {
    const old = installations;
    const next = (await api("installations")).installations;
    if (JSON.stringify(next) === JSON.stringify(old)) return;
    installations = next;
    render();
    if (installations.some(j => j.status === "completed" && old.some(o => o.host.name === j.host.name && o.status !== "completed"))) refresh();
  } finally { pollingInstallations = false; }
}
async function installAgent(a) {
  dialog("Установить агент · " + a.host, form("", "Установить агент", "Подключение по SSH под root. Недостающие Docker и агент будут установлены, служба добавлена в автозапуск. Поддерживается Ubuntu amd64. Существующий агент будет проверен без обновления."), async () => {
    await api("hosts/" + encodeURIComponent(a.host) + "/install", a.reinstallMissing ? {reinstallMissing: true} : {});
    $("#dialog").close();
    await pollInstallations();
    render();
  });
}
function removeFromHost({host}, uninstall) {
  const saved = hosts.find(h => h.name === host);
  if (!saved) throw Error(human("host_not_found"));
  const label = uninstall ? "Удалить агента" : "Удалить сервер из приложения";
  confirmAction(label + " · " + host, uninstall
    ? "Union Deploy остановит службу на VPS и удалит агент. Выполнение расписаний агента прекратится. Данные и резервные копии сохранятся."
    : "Сервер исчезнет из локального инвентаря. Агент и сервисы на VPS продолжат работу.", async () => {
    await api("hosts/" + encodeURIComponent(host) + (uninstall ? "/uninstall" : "/remove"), saved);
    $("#dialog").close();
    delete observations[host];
    installations = installations.filter(j => j.host.name !== host);
    if (!uninstall) {
      hosts = hosts.filter(h => h.name !== host);
      location.replace("#fleet");
    }
    message(uninstall ? "Агент удалён с VPS." : "Сервер удалён из приложения.");
    render();
    await refresh();
  }, label);
}
const actions = {
  hostActions,
  showDestination,
  uninstall: a => removeFromHost(a, true),
  removeHost: a => removeFromHost(a, false),
  installAgent,
  retryInstall: async (a) => {
    await api("hosts/" + encodeURIComponent(a.host) + "/install/retry", {});
    await pollInstallations();
    render();
  },
  addHost: createHost,
  deploy,
  dockerImage,
  serviceSettings,
  vault,
  repository,
  destination,
  state: toggleState,
  backup,
  verify,
  operation,
  findOperation,
  editRaw,
  close: () => $("#dialog").close(),
  refreshOperation: loadOperation,
  retry: async (a) => {
    const row = await api(
      "requests/" + encodeURIComponent(a.id) + "/retry",
      {},
    );
    message(
      row.unknown
        ? "Ответ всё ещё неизвестен. Запрос сохранён."
        : row.response?.error
          ? human(row.response.error.code)
          : "Ответ подтверждён.",
    );
    await loadHistory();
    render();
    refresh();
  },
};
document.addEventListener("click", async (e) => {
  const el = e.target.closest("[data-action]");
  if (!el) return;
  const key = el.dataset.action + el.dataset.args;
  if (busy.has(key)) return;
  busy.add(key);
  el.disabled = true;
  try {
    await actions[el.dataset.action](JSON.parse(el.dataset.args || "{}"));
  } catch (error) {
    message(error.message);
  } finally {
    busy.delete(key);
    el.disabled = false;
  }
});
function toggleMenu(open) {
  $("#sidebar").classList.toggle("open", open);
  $(".scrim").hidden = !open;
  $("#menu").setAttribute("aria-expanded", String(open));
  if (open) $(".nav[aria-current]").focus();
}
$("#menu").onclick = () => toggleMenu(true);
$(".scrim").onclick = () => { toggleMenu(false); $("#menu").focus(); };
$("#sidebar").addEventListener("click", e => { if (e.target.closest("a")) toggleMenu(false); });
document.addEventListener("keydown", e => {
  if (e.key === "Escape" && $("#sidebar").classList.contains("open")) {
    toggleMenu(false);
    $("#menu").focus();
  }
});
$("#view").addEventListener("change", e => {
  if (e.target.id === "operation-filter") {
    operationFilter = e.target.value;
    render();
    $("#operation-filter")?.focus();
  } else if (e.target.id === "mapped-service") {
    mappedService = e.target.value;
    render();
    $("#mapped-service")?.focus();
  }
});
$("#primary").onclick = () => {
  const names = {
    overview: "addHost",
    fleet: "addHost",
    nepods: "deploy",
    backups: "repository",
    operations: "findOperation",
  };
  Promise.resolve()
    .then(() => actions[names[view]]())
    .catch((e) => message(e.message));
};
$("#refresh").onclick = refresh;
$("#close-dialog").onclick = () => $("#dialog").close();
$("#dialog").addEventListener("close", () => { activeOperation = null; });
$("#view").addEventListener("click", e => {
  if (e.target.closest(".copy-value")) return copyConnectionValue(e);
});
window.addEventListener("hashchange", () => { if (token) readRoute(); });
readRoute();
if (!token) {
  warn("Откройте приватную ссылку из терминала после запуска union ui.");
  $("#view").innerHTML = panel(
    "Подключиться к локальному UI",
    `<form id="auth" class="auth"><label>Ссылка текущей сессии из терминала<input name="link" type="password" required autocomplete="off" placeholder="http://127.0.0.1:8787/#token=…"></label><button class="button primary">Подключиться</button></form>`,
  );
  $("#auth").onsubmit = (e) => {
    e.preventDefault();
    try {
      const url = new URL(new FormData(e.target).get("link"));
      const v = new URLSearchParams(url.hash.slice(1)).get("token");
      if (!v) throw Error();
      sessionStorage.setItem("union-session", v);
      location.reload();
    } catch {
      message("Вставьте полную ссылку из терминала.");
    }
  };
} else refresh();
setInterval(() => {
  if (!document.hidden) refresh();
}, 15000);
setInterval(() => {
  if (!document.hidden && activeOperation) loadOperation();
}, 5000);

setInterval(() => {
  if (!document.hidden && token) pollInstallations().catch(e => warn(e.message));
}, 2000);
