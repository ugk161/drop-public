'use strict';

// 本机转发：手机 -> 本机局域网 IP:8088 (这个 Node 进程) -> 127.0.0.1:18088 (lansend)
//
// 为什么多这一层：这台电脑的 Wi-Fi 被 Windows 当成“公用网络”，防火墙只放行
// node.exe 的入站，lansend.exe 直接被挡。Node 已经在防火墙的允许名单里，
// 所以让它做一个纯透明的字节转发，不缓存、不改上传内容。

const http = require('http');

const LISTEN_HOST = '0.0.0.0';
const LISTEN_PORT = 8088;
const UPSTREAM_HOST = '127.0.0.1';
const UPSTREAM_PORT = 18088;

const HOP_BY_HOP = new Set([
  'connection', 'keep-alive', 'proxy-authenticate', 'proxy-authorization',
  'te', 'trailer', 'transfer-encoding', 'upgrade'
]);

function cleanHeaders(headers) {
  const out = {};
  for (const [k, v] of Object.entries(headers)) {
    if (!HOP_BY_HOP.has(k.toLowerCase())) out[k] = v;
  }
  return out;
}

const server = http.createServer((req, res) => {
  const headers = cleanHeaders(req.headers);
  // 保留原始 Host 给 lansend 做同源判断（Origin 对比的是浏览器地址栏里的 Host）
  headers['x-forwarded-host'] = req.headers.host || '';
  headers.host = `${UPSTREAM_HOST}:${UPSTREAM_PORT}`;
  headers['x-forwarded-for'] = req.socket.remoteAddress || '';

  const upReq = http.request({
    host: UPSTREAM_HOST,
    port: UPSTREAM_PORT,
    method: req.method,
    path: req.url,
    headers
  }, (upRes) => {
    const out = cleanHeaders(upRes.headers);
    res.writeHead(upRes.statusCode || 502, out);
    upRes.on('error', () => res.destroy());
    upRes.pipe(res);
  });

  upReq.on('error', (err) => {
    if (!res.headersSent) {
      res.writeHead(502, { 'Content-Type': 'text/plain; charset=utf-8', 'Cache-Control': 'no-store' });
    }
    if (!res.writableEnded) res.end('投递后端不可用: ' + err.message);
  });

  req.on('aborted', () => upReq.destroy());
  res.on('close', () => { if (!res.writableEnded) upReq.destroy(); });
  req.on('error', () => upReq.destroy());
  req.pipe(upReq);
});

// 大视频上传可能要好几分钟，请求体超时关掉；但请求头必须限时，
// 否则连上不发数据的连接会一直占着 socket。
server.requestTimeout = 0;
server.headersTimeout = 60000;
server.timeout = 0;

server.on('clientError', (_err, socket) => {
  socket.end('HTTP/1.1 400 Bad Request\r\n\r\n');
});
server.on('error', (err) => {
  console.error('pc-drop-proxy:', err.message);
  process.exit(1);
});
server.listen(LISTEN_PORT, LISTEN_HOST, () => {
  console.log(`pc-drop-proxy: ${LISTEN_HOST}:${LISTEN_PORT} -> ${UPSTREAM_HOST}:${UPSTREAM_PORT}`);
});
