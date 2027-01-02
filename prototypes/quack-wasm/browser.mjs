import { AsyncDuckDB, VoidLogger } from "@duckdb/duckdb-wasm";

const output = document.querySelector("#output");
const run = document.querySelector("#run");
const useHttp = location.protocol === "http:";
const port = location.port || (useHttp ? "80" : "443");
const endpoint = `quack:${location.hostname}:${port}`;

function log(label, value) {
  output.textContent += `${label}: ${JSON.stringify(value)}\n`;
}

function expect(condition, message) {
  if (!condition) throw new Error(message);
}

async function observe(label, path = "/probe", method = "GET") {
  const response = await fetch(path, { method, cache: "no-store" });
  if (!response.ok) throw new Error(`${label}: ${response.status} ${await response.text()}`);
  const evidence = await response.json();
  log(label, evidence);
  return evidence;
}

run.onclick = async () => {
  run.disabled = true;
  output.textContent = "";
  const db = new AsyncDuckDB(new VoidLogger(), new Worker("/duckdb-browser-base.worker.js"));
  try {
    const tag = `publish-${crypto.randomUUID()}`;
    log("Requested Version Tag and row ID", tag);
    await db.instantiate("/duckdb-base.wasm");
    const version = await db.getVersion();
    expect(version.replace(/^v/, "") === "2.0.1", `Unexpected Wasm engine ${version}`);
    const conn = await db.connect();
    await conn.query("SET autoinstall_known_extensions=false");
    await conn.query(`SET custom_extension_repository='${location.origin}/extensions'`);
    await conn.query("LOAD quack");
    await conn.query(`ATTACH '${endpoint}' AS workspace (TOKEN 'prototype-placeholder-not-secret', DISABLE_SSL ${useHttp}, HEARTBEAT_TIMEOUT 600)`);
    await conn.query("CONNECT workspace");
    const server = (await conn.query("SELECT version() AS version")).get(0).version;
    expect(server.replace(/^v/, "") === "2.0.1", `Unexpected Container engine ${server}`);
    log("DuckDB versions (browser / Container)", [version, server]);

    const before = await observe("Before write");
    expect(before.fuse.startsWith("fuse"), "The scratch Database File must be on FUSE");
    expect(before.postgres === "quackfs_probe@127.0.0.1", "Expected Container-local PostgreSQL");
    await observe("Ordinary no-op Named Checkpoint", `/probe/named?tag=noop-${tag.slice(8)}`, "POST");
    const noop = await observe("After ordinary no-op");
    expect(noop.history.length === before.history.length, "Ordinary no-op created a Snapshot Commit");

    await conn.query("BEGIN TRANSACTION");
    await conn.query(`INSERT INTO sample VALUES ('${tag}')`);
    await conn.query("COMMIT");
    const row = (await conn.query(`SELECT id FROM sample WHERE id = '${tag}'`)).get(0)?.id;
    expect(row === tag, "Browser did not read its committed row");
    const committed = await observe("After Quack COMMIT");
    expect(committed.walBytes > 0, "Quack COMMIT did not leave a WAL File");
    expect(committed.history.length === before.history.length, "Quack COMMIT changed Snapshot history");

    await conn.query("CHECKPOINT");
    const checkpointed = await observe("After DuckDB CHECKPOINT");
    expect(checkpointed.walBytes === null, "DuckDB CHECKPOINT did not remove the WAL File");
    const priorLayers = new Set(before.history.map(entry => entry.layer_id));
    const newLayers = checkpointed.history.filter(entry => !priorLayers.has(entry.layer_id));
    expect(newLayers.length === 1, "Expected exactly one new Snapshot Commit");
    const walCommit = newLayers[0];
    log("Snapshot Commit created by WAL removal", walCommit);
    const walSnapshot = await observe("Read WAL-triggered Snapshot", `/probe/snapshot?tag=${walCommit.tag}`, "POST");
    expect(walSnapshot.rows?.includes(tag), "WAL-triggered Snapshot lacks committed row");

    const reply = await fetch(`/probe/named?tag=${tag}&loseReply=1`, { method: "POST" });
    const replyText = await reply.text();
    log("Publish with simulated lost reply", { status: reply.status, detail: replyText });
    expect(reply.status === 504 && replyText.startsWith("Prototype discarded"), "Lost-reply simulation did not run");
    const afterNamed = await observe("After named Checkpoint");
    const exact = await observe("Exact requested tag lookup after lost reply", `/probe/snapshot?tag=${tag}`, "POST");
    const afterLookup = await observe("After exact lookup");
    expect(JSON.stringify(afterLookup.history) === JSON.stringify(afterNamed.history), "Exact lookup changed Snapshot history");
    const attributed = afterLookup.history.find(entry => entry.tag === tag);
    const passes = attributed?.layer_id === walCommit.layer_id && exact.rows?.includes(tag);
    log("Publish verdict", passes ? "PASS: exact tag identifies WAL-triggered Snapshot" : "FAIL: exact requested tag does not identify WAL-triggered Snapshot");
  } catch (error) {
    log("Probe error", error.message);
  } finally {
    await db.terminate();
    run.disabled = false;
  }
};

run.disabled = false;
