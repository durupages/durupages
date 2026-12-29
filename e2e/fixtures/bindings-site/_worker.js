/**
 * Copyright 2026 JC-Lab
 * SPDX-License-Identifier: EPL-2.0
 */

// Reports whether PostgreSQL answers through the DB binding and when dialled
// directly. PostgreSQL replies to an SSLRequest with one byte, S or N, so no
// driver is needed.
import { connect } from "cloudflare:sockets";

async function probe(address) {
  try {
    const socket = connect(address);
    const writer = socket.writable.getWriter();
    await writer.write(new Uint8Array([0, 0, 0, 8, 4, 210, 22, 47]));
    const { value } = await socket.readable.getReader().read();
    return new TextDecoder().decode(value);
  } catch {
    return "refused";
  }
}

export default {
  async fetch(request, env) {
    return Response.json({
      binding: await probe(new URL(env.DB.connectionString).host),
      direct: await probe(env.DB_ADDRESS),
    });
  },
};
