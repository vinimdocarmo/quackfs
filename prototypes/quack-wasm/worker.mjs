import { Container, switchPort } from "@cloudflare/containers";

const placeholder = "prototype-placeholder-not-secret";
const encoder = new TextEncoder();
const cookie = "quack-prototype";

export class Workspace extends Container {
  defaultPort = 9494;
  requiredPorts = [9494, 9495];
  sleepAfter = "15m";
  enableInternet = false;
  envVars = { QUACK_TOKEN: this.env.QUACK_TOKEN };
}

function injectConnectionToken(bytes, token) {
  // Wire v3: u16 field IDs, varint values, and 0xffff ends the header.
  // Header fields: type (1); optional connection ID (2); client query ID (3).
  const view = new DataView(bytes.buffer);
  let offset = 0;
  function field() {
    const id = view.getUint16(offset, true);
    offset += 2;
    return id;
  }
  function skipVarint() {
    for (let count = 0; count < 10 && offset < bytes.length; count++) {
      if (bytes[offset++] < 128) return;
    }
    throw new Error("Invalid header varint");
  }
  if (field() !== 1) throw new Error("Missing message type");
  const type = bytes[offset++];
  if (type !== 1) return type;
  if (field() !== 3) throw new Error("Unexpected connection request header");
  skipVarint();
  if (field() !== 0xffff || field() !== 1 || bytes[offset++] !== placeholder.length) {
    throw new Error("Missing connection token");
  }
  const end = offset + placeholder.length;
  if (new TextDecoder().decode(bytes.subarray(offset, end)) !== placeholder) {
    throw new Error("Expected the public placeholder");
  }
  bytes.set(encoder.encode(token), offset);
  return type;
}

export default {
  async fetch(request, env) {
    const url = new URL(request.url);
    if (!/^[0-9a-f]{32}$/.test(env.QUACK_TOKEN ?? "") ||
        !/^[0-9a-f]{32}$/.test(env.GATE_PASSWORD ?? "") ||
        env.GATE_PASSWORD === env.QUACK_TOKEN) {
      return new Response("Configure separate prototype secrets", { status: 503 });
    }
    if (url.pathname === "/login" && request.method === "POST") {
      const form = await request.formData();
      if (form.get("password") !== env.GATE_PASSWORD) {
        return new Response("Access denied", { status: 403 });
      }
      const secure = url.protocol === "https:" ? "; Secure" : "";
      return new Response(null, {
        status: 303,
        headers: {
          Location: "/",
          "Set-Cookie": `${cookie}=${env.GATE_PASSWORD}; Path=/; HttpOnly; SameSite=Strict${secure}`,
        },
      });
    }

    const cookies = request.headers.get("Cookie")?.split(/;\s*/) ?? [];
    if (!cookies.includes(`${cookie}=${env.GATE_PASSWORD}`)) {
      if (url.pathname !== "/") return new Response("Access denied", { status: 403 });
      return new Response(
        '<title>Quack prototype access</title><form method="post" action="/login"><label>Access password <input type="password" name="password" autocomplete="current-password" required></label> <button>Sign in</button></form>',
        { headers: { "Content-Type": "text/html; charset=utf-8", "Cache-Control": "no-store" } },
      );
    }

    if (url.pathname === "/duckdb-base.wasm" && request.method === "GET") {
      const object = await env.ENGINE.get("duckdb-base.wasm");
      if (!object) return new Response("Wasm object missing from R2", { status: 404 });
      return new Response(object.body, {
        headers: { "Content-Type": "application/wasm", "Content-Length": String(object.size) },
      });
    }
    const probe = url.pathname === "/probe" || url.pathname.startsWith("/probe/");
    if (!probe && url.pathname !== "/quack") return env.ASSETS.fetch(request);
    if (request.method !== "GET" && request.headers.get("Origin") !== url.origin) {
      return new Response("Expected same-origin browser request", { status: 403 });
    }
    const workspace = env.WORKSPACE.get(env.WORKSPACE.idFromName("prototype"));
    if (probe) {
      const upstream = new Request(`http://container${url.pathname}${url.search}`, {
        method: request.method,
      });
      const response = await workspace.fetch(switchPort(upstream, 9495));
      if (url.pathname === "/probe/named" && url.searchParams.has("loseReply") && response.ok) {
        await response.arrayBuffer();
        return new Response("Prototype discarded the successful Manager reply", { status: 504 });
      }
      return response;
    }
    if (request.method !== "POST") return new Response(null, { status: 405 });

    // This prototype buffers requests to examine the handshake. Responses stream unchanged.
    const bytes = new Uint8Array(await request.arrayBuffer());
    let type;
    try {
      type = injectConnectionToken(bytes, env.QUACK_TOKEN);
    } catch {
      return new Response("Invalid Quack v3 message", { status: 400 });
    }
    const response = await workspace.fetch(new Request("http://container/quack", {
      method: "POST",
      headers: { "Content-Type": "application/vnd.duckdb" },
      body: bytes,
    }));
    console.log("Quack request type", type, "status", response.status);
    return response;
  },
};
