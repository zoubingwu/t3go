import { execFileSync } from "node:child_process";
import { once } from "node:events";
import { readFile } from "node:fs/promises";
import { createServer as httpServer } from "node:http";
import { createServer as httpsServer } from "node:https";
import { connect as tunnel } from "node:net";
import { join } from "node:path";

export async function releaseProxy(root, host, handle) {
  const cert = join(root, "ca.pem"),
    key = join(root, "key.pem");
  execFileSync(
    "openssl",
    [
      "req",
      "-newkey",
      "rsa:2048",
      "-nodes",
      "-x509",
      "-subj",
      "/CN=" + host,
      "-addext",
      "subjectAltName=DNS:" + host,
      "-days",
      "2",
      "-keyout",
      key,
      "-out",
      cert,
    ],
    { stdio: "ignore" },
  );
  const endpoint = httpsServer(
    { cert: await readFile(cert), key: await readFile(key) },
    handle,
  );
  const proxy = httpServer((req, res) => res.writeHead(404).end());
  const sockets = new Set();
  proxy.on("connection", (s) => {
    sockets.add(s);
    s.on("close", () => sockets.delete(s));
  });
  proxy.on("connect", (req, socket, head) => {
    socket.on("error", () => {});
    if (req.url !== host + ":443") {
      socket.end("HTTP/1.1 502 Bad Gateway\r\n\r\n");
      return;
    }
    const dest = tunnel(endpoint.address().port, "127.0.0.1", () => {
      socket.write("HTTP/1.1 200 Connection Established\r\n\r\n");
      if (head.length) dest.write(head);
      socket.pipe(dest).pipe(socket);
    });
    dest.on("error", () => socket.destroy());
    socket.on("close", () => dest.destroy());
  });
  for (const server of [endpoint, proxy]) {
    server.listen(0, "127.0.0.1");
    await once(server, "listening");
  }
  const url = "http://127.0.0.1:" + proxy.address().port;
  return {
    env: {
      HTTPS_PROXY: url,
      HTTP_PROXY: url,
      https_proxy: url,
      http_proxy: url,
      NO_PROXY: "127.0.0.1,localhost",
      no_proxy: "127.0.0.1,localhost",
      NODE_USE_ENV_PROXY: "1",
      NODE_EXTRA_CA_CERTS: cert,
      SSL_CERT_FILE: cert,
    },
    close() {
      for (const s of sockets) s.destroy();
      proxy.close();
      endpoint.close();
    },
  };
}
