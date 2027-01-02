import { copyFile, mkdir, writeFile } from "node:fs/promises";
import { build } from "esbuild";

await mkdir("public", { recursive: true });
await copyFile("index.html", "public/index.html");
await copyFile(
  "node_modules/@duckdb/duckdb-wasm/dist/duckdb-browser-base.worker.js",
  "public/duckdb-browser-base.worker.js",
);
await build({ entryPoints: ["browser.mjs"], outfile: "public/browser.js", bundle: true, format: "esm" });

// Keep even extension downloads on the Worker origin. DuckDB checks upstream signatures at LOAD.
for (const name of ["quack", "httpfs"]) {
  const file = `${name}.duckdb_extension.wasm`;
  const directory = "public/extensions/v2.0.1/wasm_eh";
  await mkdir(directory, { recursive: true });
  const response = await fetch(`https://extensions.duckdb.org/v2.0.1/wasm_eh/${file}`);
  if (!response.ok) throw new Error(`${file}: HTTP ${response.status}`);
  await writeFile(`${directory}/${file}`, new Uint8Array(await response.arrayBuffer()));
}
