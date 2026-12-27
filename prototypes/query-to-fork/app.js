"use strict";

const byId = (id) => document.getElementById(id);
const sql = byId("sql");
const dialog = byId("fork-dialog");
const layoutButtons = document.querySelectorAll("[data-layout]");
const defaultSQL = "SELECT * FROM orders ORDER BY id;";
let databases = [];
let target = "sales.duckdb";
let layout = new URLSearchParams(location.search).get("variant") === "page" ? "page" : "beside";
let showingHistory = false;
let forkSource;
let displayedRevision = -1;
const editors = new Map();
const inFlight = new Map();

function editor(file) {
  if (!editors.has(file)) editors.set(file, { draft: defaultSQL });
  return editors.get(file);
}

function text(tag, value) {
  const element = document.createElement(tag);
  element.textContent = value;
  return element;
}

function showResults(result, file) {
  const region = byId("results");
  region.replaceChildren();
  if (!result?.columns) return;
  const table = document.createElement("table");
  table.createCaption().textContent = `Results from ${file}`;
  const heading = table.createTHead().insertRow();
  for (const column of result.columns) {
    const cell = text("th", column);
    cell.scope = "col";
    heading.append(cell);
  }
  const body = table.createTBody();
  for (const row of result.rows) {
    const tr = body.insertRow();
    for (const value of row) tr.append(text("td", value ?? "NULL"));
  }
  region.append(table);
  if (!result.rows.length) region.append(text("p", "No rows returned."));
  if (result.truncated) region.append(text("p", "More rows were available. The preview is capped."));
}

function chooseFork(file, tag) {
  forkSource = { file, tag };
  byId("fork-source").textContent = file;
  byId("fork-tag").textContent = tag;
  byId("fork-name").value = "";
  byId("fork-error").textContent = "";
  dialog.showModal();
}

function showVersions(database) {
  const versions = byId("versions");
  versions.replaceChildren();
  for (const [index, version] of database.history.entries()) {
    const row = document.createElement("li");
    const entry = document.createElement("div");
    entry.className = "entry row";
    entry.append(text("code", version.tag));
    const fork = text("button", "Fork");
    fork.type = "button";
    fork.setAttribute("aria-label", `Fork ${version.tag}`);
    fork.onclick = () => chooseFork(database.name, version.tag);
    entry.append(fork);
    const metadata = text("small", `${index === 0 ? "Latest confirmed · " : "Confirmed · "}${new Date(version.createdAt).toLocaleString()}`);
    row.append(entry, metadata);
    versions.append(row);
  }
  if (!database.history.length) versions.append(text("li", "No confirmed versions yet."));
}

function render() {
  const database = databases.find((item) => item.name === target);
  if (!database) return;
  const state = editor(target);
  const request = inFlight.get(target);
  const publishing = request === "publish";
  const selector = byId("database");
  selector.replaceChildren(...databases.map((item) => new Option(item.name, item.name)));
  selector.value = target;
  selector.disabled = false;
  byId("target-name").textContent = target;
  byId("target-kind").hidden = false;
  byId("target-kind").textContent = database.source ? "Writable fork" : "Live · Writable";
  const lineage = byId("lineage");
  lineage.replaceChildren();
  if (database.source) {
    lineage.append(`Forked from ${database.source.file} at `, text("code", database.source.tag));
  } else {
    lineage.textContent = "Queries run on the live working database.";
  }
  sql.value = state.draft;
  byId("run").disabled = !!request || database.pending;
  byId("run").textContent = `Run SQL on ${target}`;
  byId("publish").disabled = !!request;
  const retrying = database.pending || (state.publicationId && !publishing);
  byId("publish").textContent = retrying ? "Retry Publish version" : "Publish version";
  byId("sql-status").textContent = publishing ? "Publishing…" :
    state.message || (database.pending ? "Version not confirmed" :
      database.dirty ? "Changes committed to the working database." : "");
  const latest = database.history[0];
  const workingVersion = byId("working-version");
  workingVersion.replaceChildren();
  if (latest) workingVersion.append("Latest confirmed version ", text("code", latest.tag));
  if (database.dirty && !database.pending) workingVersion.append(". Working changes still need publication confirmation.");
  const historyFile = byId("history-file");
  historyFile.replaceChildren(text("strong", target));
  if (publishing) historyFile.append(" · Publishing…");
  else if (database.pending) historyFile.append(" · Version not confirmed for the last Publish request.");
  else if (database.dirty) historyFile.append(" · Working changes need a confirmed version.");
  showVersions(database);
  showResults(state.result, target);
  byId("wal").textContent = database.wal ? "WAL File present" : "No WAL File";
  byId("drop-option").hidden = target !== "bulk.duckdb";
  byId("workspace").classList.toggle("beside", layout === "beside" && showingHistory);
  byId("editor").hidden = layout === "page" && showingHistory;
  byId("history").hidden = !showingHistory;
  byId("editor-view").hidden = layout === "beside";
  byId("editor-view").setAttribute("aria-pressed", String(!showingHistory));
  const historyButton = byId("history-view");
  historyButton.textContent = layout === "beside" && showingHistory ? "Close version history" : "Version history";
  historyButton.setAttribute("aria-pressed", String(showingHistory));
  for (const button of layoutButtons) {
    button.setAttribute("aria-pressed", String(button.dataset.layout === layout));
  }
}

async function request(path, data) {
  const response = await fetch(path, data ? {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(data),
  } : undefined);
  const body = await response.json();
  if (!response.ok) throw new Error(body.error);
  if (body.revision > displayedRevision) {
    databases = body.databases;
    displayedRevision = body.revision;
  }
  return body.result;
}

async function refresh() {
  try {
    await request("/state");
    render();
  } catch (error) {
    byId("notice").textContent = `Could not refresh history. ${error.message}`;
  }
}

async function operate(action, args) {
  const file = target;
  const state = editor(file);
  inFlight.set(file, action);
  byId("notice").textContent = "";
  render();
  try {
    const result = await request(`/${action}`, { file, ...args });
    state.message = result.message;
    if (action === "query") state.result = result;
    if (action === "publish" && result.message !== "Version not confirmed") {
      state.publicationId = null;
    }
    if (result.method) state.message += ` · ${result.method}`;
  } catch (error) {
    state.message = action === "publish" ? "Version not confirmed" : error.message;
    await refresh();
  } finally {
    inFlight.delete(file);
    render();
  }
}

byId("database").onchange = (event) => {
  target = event.target.value;
  byId("notice").textContent = "";
  render();
};
sql.oninput = () => { editor(target).draft = sql.value; };
byId("run").onclick = () => operate("query", { sql: sql.value });
byId("publish").onclick = () => {
  const state = editor(target);
  state.publicationId ??= crypto.randomUUID();
  const drop = byId("drop-reply");
  const dropReply = !byId("drop-option").hidden && drop.checked;
  drop.checked = false;
  return operate("publish", { id: state.publicationId, dropReply });
};
byId("sample").onclick = () => {
  const sample = target === "bulk.duckdb"
    ? "CREATE TABLE batch AS SELECT i FROM range(10000) AS t(i);"
    : "INSERT INTO orders SELECT max(id) + 1, 'North', 99.00 FROM orders;";
  editor(target).draft = sample;
  sql.value = sample;
  sql.focus();
};
byId("history-view").onclick = () => {
  showingHistory = layout === "page" || !showingHistory;
  render();
  if (showingHistory) refresh();
};
byId("editor-view").onclick = () => {
  showingHistory = false;
  render();
  sql.focus();
};
byId("refresh").onclick = refresh;
byId("fork-cancel").onclick = () => dialog.close();
dialog.addEventListener("cancel", (event) => {
  if (byId("fork-submit").disabled) event.preventDefault();
});
byId("fork-form").onsubmit = async (event) => {
  event.preventDefault();
  const submit = byId("fork-submit");
  const cancel = byId("fork-cancel");
  submit.disabled = true;
  cancel.disabled = true;
  byId("fork-error").textContent = "Creating fork…";
  try {
    const result = await request("/fork", { ...forkSource, target: byId("fork-name").value });
    target = result.target;
    showingHistory = false;
    dialog.close();
    byId("notice").textContent = `Fork created. Queries now run on ${target}.`;
    render();
    sql.focus();
  } catch (error) {
    byId("fork-error").textContent = error.message;
  } finally {
    submit.disabled = false;
    cancel.disabled = false;
  }
};
for (const button of layoutButtons) {
  button.onclick = () => {
    layout = button.dataset.layout;
    const url = new URL(location.href);
    url.searchParams.set("variant", layout);
    history.replaceState(null, "", url);
    render();
  };
}
refresh();
