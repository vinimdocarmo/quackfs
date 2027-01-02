import { AsyncDuckDB, VoidLogger } from "@duckdb/duckdb-wasm";

const output = document.querySelector("#output");
const run = document.querySelector("#run");
const cancelProbe = document.querySelector("#cancel-probe");
const cancel = document.querySelector("#cancel");
const placeholder = "prototype-placeholder-not-secret";
const useHttp = location.protocol === "http:";
// Quack uses 9494 when no port is supplied, even for HTTPS.
const port = location.port || (useHttp ? "80" : "443");
const endpoint = `quack:${location.hostname}:${port}`;
const tlsOption = `, DISABLE_SSL ${useHttp}`;
const pause = (ms) => new Promise(resolve => setTimeout(resolve, ms));
let db;
let conn;

function log(message) {
  output.textContent += `${new Date().toISOString().slice(11, 23)} ${message}\n`;
}

async function attach(alias, timeout = "") {
  await conn.query(`ATTACH '${endpoint}' AS ${alias} (TOKEN '${placeholder}'${tlsOption}${timeout})`);
}

async function sample(alias) {
  const rows = await conn.query(`SELECT count(*) AS n, sum(i) AS total FROM ${alias}.main.sample`);
  const { n, total } = rows.get(0);
  if (Number(n) !== 10 || Number(total) !== 45) throw new Error("Unexpected data");
  log(`${alias}: count=${n}, sum=${total}`);
}

run.onclick = async () => {
  run.disabled = true;
  try {
    db = new AsyncDuckDB(new VoidLogger(), new Worker("/duckdb-browser-base.worker.js"));
    await db.instantiate("/duckdb-base.wasm");
    const version = await db.getVersion();
    const features = await db.getFeatureFlags();
    log(`Wasm engine ${version}, base bundle, flags=${features}`);
    if (version.replace(/^v/, "") !== "2.0.1") throw new Error("Unexpected Wasm engine version");
    conn = await db.connect();
    await conn.query("SET autoinstall_known_extensions=false");
    await conn.query(`SET custom_extension_repository='${location.origin}/extensions'`);
    await conn.query("LOAD quack");
    log("LOAD quack succeeded");
    await attach("raised", ", HEARTBEAT_TIMEOUT 600");
    await sample("raised");

    const session = await conn.query("SELECT quack_connection_id('raised') AS id");
    await conn.query("CONNECT raised");
    const server = await conn.query("SELECT version() AS version");
    log(`Container ${server.get(0).version}, session ${session.get(0).id}`);
    await conn.query("DISCONNECT");
    const bulk = await conn.query(`
      SELECT * FROM quack_query_by_name(
        'raised', 'SELECT i, hash(i) AS payload FROM range(100000) AS t(i)'
      )
    `);
    if (bulk.numRows !== 100000) throw new Error("Incomplete bulk response");
    log(`Bulk query: ${bulk.numRows} rows`);

    await attach("baseline");
    await sample("baseline");
    log("Waiting 70 s without traffic to either session (default 60 s vs raised 600 s)");
    await pause(70_000);
    await sample("raised");
    const afterIdle = await conn.query("SELECT quack_connection_id('raised') AS id");
    log(`Raised lease kept the same session: ${session.get(0).id === afterIdle.get(0).id}`);
    try {
      await sample("baseline");
      log("Default lease stayed alive");
    } catch (error) {
      log(`Default lease after idle: ${error.message}`);
    }
    cancelProbe.disabled = false;
  } catch (error) {
    log(error.message);
  }
};

cancelProbe.onclick = async () => {
  cancelProbe.disabled = true;
  try {
    await conn.query("CONNECT raised");
    log("Starting bounded remote aggregate via send()");
    const sent = conn.send("SELECT sum(sin(i)) FROM range(250000000) AS t(i)");
    cancel.disabled = false;
    const result = await sent;
    for await (const batch of result) log(`Remote aggregate returned ${batch.numRows} row`);
  } catch (error) {
    log(`Aggregate stopped: ${error.message}`);
  } finally {
    cancel.disabled = true;
    await conn.query("DISCONNECT");
    cancelProbe.disabled = false;
  }
};

cancel.onclick = async () => {
  cancel.disabled = true;
  log("Requested cancelSent()");
  log(`cancelSent() returned ${await conn.cancelSent()}`);
};

run.disabled = false;
