const state = { config: {}, path: "", browserTarget: null, browserMode: "file", browserPath: "" };
const $ = (selector) => document.querySelector(selector);

const overrides = {
  "d9.logging_level": { type: "radio", options: ["debug", "info", "warn", "error"] },
  "d9.traffic_engine": { type: "radio", options: ["vat", "trafficglobal", "d9traffic"] },
  "d9.auto_start_traffic_engine": { type: "checkbox" },
  "d9.auto_open_ui_in_browser": { type: "checkbox" },
  "atc.listen_all_frequencies": { type: "checkbox" },
  "atc.strict_flightplan_matching": { type: "checkbox" },
  "atc.airlines_file": { type: "file" },
  "atc.atc_data_file": { type: "file" },
  "atc.atc_regions_file": { type: "file" },
  "atc.atc_holds_file": { type: "file" },
  "atc.atc_nav_data_file": { type: "file" },
  "atc.atc_fixes_file": { type: "file" },
  "atc.airports_cifp_dir": { type: "directory" },
  "atc.airports_data_file": { type: "file" },
  "atc.voices.piper.application": { type: "file" },
  "atc.voices.piper.voice_directory": { type: "directory" },
  "atc.voices.sox.application": { type: "file" },
  "atc.message_buffer_size": { type: "number", step: 1, min: 1 },
  "atc.voices.handoff_valediction_factor": { type: "number", step: 1, min: 1 },
  "atc.voices.say_again_factor": { type: "number", step: 1, min: 1 },
  "vat.refresh_interval_seconds": { type: "number", step: 0.1, min: 0.1 },
  "trafficglobal.plugin_directory": { type: "directory" },
  "d9traffic.flight_plan_directory": { type: "directory" },
  "d9.resources_path": { type: "directory" }
};

function prettyName(key) {
  return key.replace(/_/g, " ").replace(/\b\w/g, c => c.toUpperCase());
}

function el(tag, attrs = {}, text = "") {
  const node = document.createElement(tag);
  for (const [key, value] of Object.entries(attrs)) {
    if (key === "class") node.className = value;
    else if (key === "for") node.htmlFor = value;
    else node.setAttribute(key, value);
  }
  if (text !== "") node.textContent = text;
  return node;
}

function createScalar(key, value, path) {
  const override = overrides[path] || {};
  const wrapper = el("div", { class: "field" });
  wrapper.appendChild(el("label", { for: `field-${path}` }, prettyName(key)));

  if (typeof value === "boolean" || override.type === "checkbox") {
    const input = el("input", { id: `field-${path}`, type: "checkbox" });
    input.checked = Boolean(value);
    input.dataset.path = path;
    input.dataset.type = "boolean";
    wrapper.appendChild(input);
  } else if (override.type === "radio") {
    const group = el("div");
    for (const option of override.options) {
      const row = el("label", { class: "radio-row" });
      const input = el("input", { type: "radio", name: `radio-${path}`, value: option });
      input.checked = value === option;
      input.dataset.path = path;
      input.dataset.type = "string";
      row.appendChild(input);
      row.appendChild(document.createTextNode(` ${option}`));
      group.appendChild(row);
    }
    wrapper.appendChild(group);
  } else if (override.type === "file" || override.type === "directory") {
    const control = el("div", { class: "path-control" });
    const input = el("input", { id: `field-${path}`, type: "text", value: value == null ? "" : String(value) });
    input.dataset.path = path;
    input.dataset.type = typeof value === "number" ? "number" : "string";
    const browse = el("button", { type: "button" }, "Browse");
    browse.addEventListener("click", () => openBrowser(input, override.type));
    control.appendChild(input); control.appendChild(browse); wrapper.appendChild(control);
  } else {
    const input = el("input", { id: `field-${path}`, type: typeof value === "number" ? "number" : "text", value: value == null ? "" : String(value) });
    if (override.step) input.step = String(override.step);
    if (override.min != null) input.min = String(override.min);
    input.dataset.path = path;
    input.dataset.type = typeof value === "number" ? (Number.isInteger(value) ? "integer" : "number") : "string";
    wrapper.appendChild(input);
  }
  return wrapper;
}

function setAtPath(config, path, value) {
  const parts = path.split(".");
  let cursor = config;
  for (let i = 0; i < parts.length - 1; i++) {
    const part = parts[i];
    const next = parts[i + 1];
    if (Array.isArray(cursor)) {
      const index = parseInt(part, 10);
      cursor = cursor[index];
    } else {
      if (cursor[part] == null) cursor[part] = /^\d+$/.test(next) ? [] : {};
      cursor = cursor[part];
    }
  }
  const finalPart = parts[parts.length - 1];
  if (Array.isArray(cursor)) cursor[parseInt(finalPart, 10)] = value;
  else cursor[finalPart] = value;
}

function readValue(input) {
  if (input.type === "radio") return input.checked ? input.value : undefined;
  if (input.dataset.type === "boolean") return input.checked;
  if (input.dataset.type === "integer") return parseInt(input.value, 10);
  if (input.dataset.type === "number") return parseFloat(input.value);
  return input.value;
}

function collect() {
  const copy = JSON.parse(JSON.stringify(state.config));
  for (const input of document.querySelectorAll("[data-path]")) {
    const value = readValue(input);
    if (value !== undefined) setAtPath(copy, input.dataset.path, value);
  }
  for (const row of document.querySelectorAll(".array[data-path]")) {
    const values = [...row.querySelectorAll(".array-input")].map(input => {
      if (row.dataset.itemType === "integer") return parseInt(input.value, 10);
      if (row.dataset.itemType === "number" ) return parseFloat(input.value);
      return input.value;
    });
    setAtPath(copy, row.dataset.path, values);
  }
  return copy;
}

function createArray(key, values, path) {
  const itemType = typeof values[0] === "number" ? (Number.isInteger(values[0]) ? "integer" : "number") : "string";
  const wrapper = el("div", { class: "array", path });
  wrapper.dataset.path = path;
  wrapper.dataset.itemType = itemType;
  const title = el("label", {}, prettyName(key));
  wrapper.appendChild(title);

  const addRow = (value = itemType === "integer" ? 0 : itemType === "number" ? 0 : "") => {
    const row = el("div", { class: "array-row" });
    const input = el("input", { class: "array-input", type: itemType === "string" ? "text" : "number", value: String(value) });
    const remove = el("button", { type: "button" }, "Remove");
    remove.addEventListener("click", () => row.remove());
    row.appendChild(input); row.appendChild(remove); wrapper.appendChild(row);
  };
  values.forEach(addRow);
  const add = el("button", { type: "button", class: "array-add" }, "+ Add");
  add.addEventListener("click", () => addRow());
  wrapper.appendChild(add);
  return wrapper;
}

function createObjectCard(key, value, path) {
  const card = el("div", { class: "object-card" });
  card.appendChild(el("strong", {}, prettyName(key)));
  for (const [childKey, childValue] of Object.entries(value)) {
    const childPath = `${path}.${childKey}`;
    card.appendChild(renderValue(childKey, childValue, childPath));
  }
  return card;
}

function renderValue(key, value, path) {
  if (Array.isArray(value)) {
    if (value.every(item => typeof item !== "object" || item === null)) return createArray(key, value, path);
    const card = el("div", { class: "object-card" });
    card.appendChild(el("strong", {}, prettyName(key)));
    value.forEach((item, index) => card.appendChild(createObjectCard(String(index + 1), item, `${path}.${index}`)));
    return card;
  }
  if (value !== null && typeof value === "object") {
    const wrapper = el("div");
    wrapper.appendChild(el("strong", {}, prettyName(key)));
    for (const [childKey, childValue] of Object.entries(value)) {
      wrapper.appendChild(renderValue(childKey, childValue, `${path}.${childKey}`));
    }
    return wrapper;
  }
  return createScalar(key, value, path);
}

function renderSections(config) {
  const sections = $("#sections");
  sections.replaceChildren();
  for (const [sectionName, value] of Object.entries(config)) {
    const details = el("details", { class: "section", open: "" });
    details.appendChild(el("summary", {}, prettyName(sectionName)));
    const body = el("div", { class: "section-body" });
    if (value !== null && typeof value === "object" && !Array.isArray(value)) {
      for (const [key, child] of Object.entries(value)) {
        body.appendChild(renderValue(key, child, `${sectionName}.${key}`));
      }
    } else {
      body.appendChild(renderValue(sectionName, value, sectionName));
    }
    details.appendChild(body);
    sections.appendChild(details);
  }
}

async function loadConfig() {
  const status = $("#status");
  try {
    const response = await fetch("/api/config");
    if (!response.ok) throw new Error((await response.json()).error || "Could not load configuration");
    const data = await response.json();
    state.config = data.config;
    state.path = data.path;
    $("#config-path").textContent = data.path;
    if (data.config.d9 && data.config.d9.traffic_engine) {
      $("#traffic-engine").textContent = data.config.d9.traffic_engine.toUpperCase();
    }
    renderSections(state.config);
    status.textContent = "Configuration loaded";
  } catch (error) {
    status.className = "error";
    status.textContent = error.message;
  }
}

async function saveConfig() {
  const status = $("#status");
  const button = $("#save");
  button.disabled = true;
  try {
    const response = await fetch("/api/config", {
      method: "PUT",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ config: collect() })
    });
    const data = await response.json();
    if (!response.ok) throw new Error(data.error || "Could not save configuration");
    status.className = "success";
    status.textContent = "Configuration saved. Restart decimal-niner for changes to take effect.";
  } catch (error) {
    status.className = "error";
    status.textContent = error.message;
  } finally {
    button.disabled = false;
  }
}

function configDirectory() {
  if (!state.path) return "/";
  const slash = state.path.lastIndexOf("/");
  const backslash = state.path.lastIndexOf("\\");
  const index = Math.max(slash, backslash);
  return index >= 0 ? state.path.substring(0, index) : ".";
}

function parentPath(path) {
  const normalized = path.replace(/\\/g, "/");
  const index = normalized.lastIndexOf("/");
  return index > 0 ? normalized.substring(0, index) : "/";
}

async function openBrowser(target, mode) {
  state.browserTarget = target;
  state.browserMode = mode;
  let initial = target.value;
  if (mode === "file" && initial) {
    const normalized = initial.replace(/\\/g, "/");
    if (!normalized.startsWith("/") && !/^\w:\//.test(normalized)) {
      initial = `${configDirectory().replace(/\\/g, "/")}/${normalized}`;
    }
    initial = parentPath(initial);
  } else if (!initial) {
    initial = mode === "file" ? configDirectory() : configDirectory();
  }
  try {
    await browse(initial);
    $("#browser").showModal();
  } catch (error) {
    $("#status").className = "error";
    $("#status").textContent = error.message;
  }
}

async function browse(path) {
  const response = await fetch(`/api/files?mode=${encodeURIComponent(state.browserMode)}&path=${encodeURIComponent(path)}`);
  const data = await response.json();
  if (!response.ok) throw new Error(data.error || "Could not read directory");
  state.browserPath = data.path;
  $("#browser-path").textContent = data.path;
  const entries = $("#browser-entries");
  entries.replaceChildren();

  for (const entry of data.entries) {
    const button = el("button", { type: "button", class: "browser-entry" });
    const icon = el("span", { class: "browser-icon" }, entry.dir ? "📁" : "📄");
    const name = el("span", { class: "browser-name", title: entry.name }, entry.name);
    button.appendChild(icon);
    button.appendChild(name);

    button.addEventListener("click", async () => {
      if (entry.dir) {
        await browse(entry.path);
      } else {
        entries.querySelectorAll(".browser-entry").forEach(row => row.classList.remove("selected"));
        button.classList.add("selected");
        state.browserPath = entry.path;
      }
    });
    entries.appendChild(button);
  }
}

async function refreshApplicationStatus() {
  try {
    const response = await fetch("/api/application", { cache: "no-store" });
    if (!response.ok) throw new Error("Status request failed");
    const status = await response.json();
    const badge = $("#app-state");
    const toggle = $("#app-toggle");
    const running = status.state === "running";
    const transient = status.state === "starting" || status.state === "stopping";

    badge.textContent = running ? "Running" : status.state === "error" ? `Error: ${status.error || "unknown"}` : status.state === "starting" ? "Starting" : status.state === "stopping" ? "Stopping" : "Stopped";
    badge.className = `state ${status.state || "stopped"}`;
    $("#traffic-engine").textContent = status.traffic_engine ? status.traffic_engine.toUpperCase() : "Not configured";

    toggle.textContent = running ? "Stop" : "Start";
    toggle.className = running ? "toggle-button stop" : "toggle-button";
    toggle.disabled = transient;
  } catch (_) {
    $("#app-state").textContent = "Unavailable";
  }
}

async function toggleApplication() {
  const isRunning = $("#app-state").classList.contains("running") || $("#app-state").classList.contains("starting");
  const action = isRunning ? "stop" : "start";
  const response = await fetch("/api/application", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ action })
  });
  const result = await response.json();
  if (!response.ok) {
    $("#control-status").className = "error";
    $("#control-status").textContent = result.error || `Could not ${action} application`;
  } else {
    $("#control-status").textContent = "";
  }
  await refreshApplicationStatus();
}

async function checkRadar() {
  const frame = $("#radar-frame");
  const status = $("#radar-status");
  try {
    const response = await fetch("http://127.0.0.1:8096/", { mode: "no-cors" });
    frame.src = "http://127.0.0.1:8096/";
    frame.hidden = false;
    status.hidden = true;
  } catch (_) {
    frame.hidden = true;
    status.hidden = false;
  }
}

for (const tab of document.querySelectorAll(".tab")) {
  tab.addEventListener("click", () => {
    document.querySelectorAll(".tab").forEach(item => item.classList.remove("active"));
    document.querySelectorAll(".tab-panel").forEach(panel => panel.classList.remove("active"));
    tab.classList.add("active");
    $("#tab-" + tab.dataset.tab).classList.add("active");
    if (tab.dataset.tab === "radar") checkRadar();
  });
}

$("#save").addEventListener("click", saveConfig);
$("#browser-select").addEventListener("click", () => {
  if (state.browserTarget) state.browserTarget.value = state.browserPath;
});
$("#app-toggle").addEventListener("click", toggleApplication);
$("#radar-retry").addEventListener("click", checkRadar);

loadConfig();
refreshApplicationStatus();
setInterval(refreshApplicationStatus, 2000);
checkRadar();
