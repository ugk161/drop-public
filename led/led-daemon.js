#!/usr/bin/env node
'use strict';

/*
 * Drop 灯带服务（HTTP，默认 127.0.0.1:18089）
 *
 * 复用资料包 dsh-led-plugin 的蓝牙桥（ble_bridge.ps1）和协议编码（lib/protocols.js），
 * 通过 BleBridge + LedControl 管理三条灯带。Go 服务把 /api/led/* 反代到这里。
 *
 * 接口：
 *   GET  /api/led/state    灯带状态 + 两张协议灯效表 + 扫描状态
 *   POST /api/led/control  控制灯带（见 applyOp）
 *   POST /api/led/scan     主动扫描周围 BLE 设备，按广播名自动重绑地址
 *
 * 所有写入都落到每条灯带自己的 override 上：颜色/亮度/开关/灯效互不覆盖。
 */

const fs = require('fs');
const http = require('http');
const path = require('path');
const { BleBridge } = require('./lib/ble');
const { LedControl } = require('./lib/control');
const { PROTO, effectsFor } = require('./lib/protocols');
const { scanDevices } = require('./lib/scan');
const { matchStrips } = require('./lib/discover');

const HOST = '127.0.0.1';
const PORT = Number(process.env.LED_PORT) || 18089;
const STRIPS_FILE = process.env.LED_STRIPS || path.join(__dirname, 'strips.json');
const APPLY_TIMEOUT_MS = 12000;

const PROTO_LABELS = { [PROTO.MR]: 'MR Star', [PROTO.ELK]: 'ELK' };
const EFFECTS = {
  [PROTO.MR]: effectsFor(PROTO.MR),
  [PROTO.ELK]: effectsFor(PROTO.ELK),
};

const log = (...a) => process.stderr.write('[led-daemon] ' + a.join(' ') + '\n');

function loadStrips() {
  let raw;
  try {
    raw = JSON.parse(fs.readFileSync(STRIPS_FILE, 'utf8'));
  } catch (e) {
    log(`读取灯带配置失败 ${STRIPS_FILE}: ${e.message}`);
    raw = [];
  }
  const list = Array.isArray(raw) ? raw : [];
  return list
    .map((s, i) => {
      const proto = String((s && s.proto) || 'mrstar').toLowerCase() === 'elk' ? PROTO.ELK : PROTO.MR;
      return {
        index: i + 1,
        address: String((s && s.address) || '').trim().toUpperCase(),
        proto,
        name: String((s && s.name) || `灯带 ${i + 1}`),
        // 广播名：默认按协议取（两条 MR 都是 GATT--DEMO，ELK 是 ELK-BLEDOM）
        match: String((s && s.match) || (proto === PROTO.ELK ? 'ELK-BLEDOM' : 'GATT--DEMO')).trim(),
      };
    })
    .filter((s) => s.address);
}

function saveStrips() {
  const data = strips.map((s) => ({ name: s.name, match: s.match, address: s.address, proto: s.proto }));
  try {
    fs.writeFileSync(STRIPS_FILE, JSON.stringify(data, null, 2) + '\n', 'utf8');
  } catch (e) {
    log(`写回灯带配置失败 ${STRIPS_FILE}: ${e.message}`);
  }
}

const strips = loadStrips();
let byAddress = new Map();
function rebuildByAddress() {
  byAddress = new Map(strips.map((s) => [s.address, s]));
}
rebuildByAddress();

const bridge = new BleBridge({
  script: path.join(__dirname, 'ble_bridge.ps1'),
  log: (m) => log(m),
  idleDisconnectSeconds: 180,
});

const control = new LedControl({
  bridge,
  strips,
  config: {
    sync: false,
    keepAliveMs: 20000,
    retryMinMs: 1000,
    retryMaxMs: 30000,
    tickMs: 1000,
    idleDisconnectSeconds: 180,
  },
  log: (m) => log(m),
  debug: (m) => log(m),
});

function httpError(status, message) {
  const e = new Error(message);
  e.status = status;
  return e;
}

// ---------------------------------------------------------------- 参数解析

function normAddr(v) {
  return String(v || '').trim().toUpperCase().replace(/[^0-9A-F:]/g, '');
}

function parseTargets(value) {
  if (value == null || value === 'all' || value === '*') return strips.slice();
  const arr = Array.isArray(value) ? value : [value];
  const out = [];
  for (const t of arr) {
    const key = String(t).trim();
    let hit = null;
    if (/^\d+$/.test(key)) hit = strips.find((s) => s.index === Number(key));
    if (!hit) hit = strips.find((s) => s.name === key);
    if (!hit) hit = strips.find((s) => s.address === normAddr(key));
    if (!hit) throw httpError(400, `未知灯带：${t}（可用编号 1/2/3、名称或地址）`);
    if (!out.includes(hit)) out.push(hit);
  }
  if (!out.length) throw httpError(400, 'targets 不能为空');
  return out;
}

function parseSingleTarget(op) {
  const raw = op.target != null ? op.target : op.targets;
  if (raw == null || raw === 'all' || Array.isArray(raw)) {
    throw httpError(400, '灯效只能指定单条灯带（target: 1/2/3）');
  }
  return parseTargets(raw)[0];
}

function parseRgb(v) {
  if (typeof v === 'number' && Number.isFinite(v)) {
    const n = Math.round(v);
    if (n < 0 || n > 0xffffff) throw httpError(400, '颜色超出范围（0..0xFFFFFF）');
    return n;
  }
  const text = String(v == null ? '' : v).trim().replace(/^#/, '');
  if (!/^[0-9a-fA-F]{6}$/.test(text)) throw httpError(400, `颜色格式不对：${v}（要 #RRGGBB）`);
  return parseInt(text, 16);
}

function parseLevel(v, name = 'level') {
  const n = Number(v);
  if (!Number.isFinite(n) || n < 0 || n > 1) throw httpError(400, `${name} 要在 0..1 之间`);
  return n;
}

function parseSpeed(v) {
  if (v == null || v === '') return null;
  const n = Number(v);
  if (!Number.isFinite(n) || n < 0 || n > 100) throw httpError(400, 'speed 要在 0..100 之间');
  return n;
}

function resolveEffect(proto, value) {
  if (value == null || value === '') return null;
  const list = EFFECTS[proto];
  const text = String(value).trim();
  if (/^\d+$/.test(text)) {
    const id = Number(text);
    if (!list.some((e) => e.id === id)) {
      throw httpError(400, `灯效 ${id} 不在 ${PROTO_LABELS[proto]} 的列表里`);
    }
    return id;
  }
  const hit = list.find((e) => e.cn === text)
    || list.find((e) => e.name.toLowerCase() === text.toLowerCase())
    || list.find((e) => e.label === text);
  if (!hit) throw httpError(400, `找不到 ${PROTO_LABELS[proto]} 灯效「${text}」`);
  return hit.id;
}

// ---------------------------------------------------------------- 状态

function state() {
  const snap = control.snapshot();
  return {
    ok: true,
    bridge: snap.bridge,
    keepAliveMs: snap.keepAliveMs,
    scan: {
      scanning: scanState.scanning,
      lastAt: scanState.lastAt,
      lastError: scanState.lastError,
      lastFound: scanState.lastFound,
      lastChanges: scanState.lastChanges,
    },
    strips: snap.strips.map((s) => {
      const cfg = byAddress.get(s.address) || {};
      return { ...s, index: cfg.index || 0, name: cfg.name || s.name };
    }),
    log: snap.log,
    effects: EFFECTS,
  };
}

function expectedSig(address) {
  const entry = control.strips.get(address);
  if (!entry) return null;
  return LedControl.signature(control.targetFor(entry));
}

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

// 把一批 patch 写进各灯带的 override，然后等写入泵真正落到硬件（或失败）
async function applyPatches(patches, reconnectTargets) {
  const before = new Map();
  for (const s of control.snapshot().strips) {
    before.set(s.address, { failures: s.failures, lastErrorAgoMs: s.lastErrorAgoMs });
  }

  if (reconnectTargets) {
    if (reconnectTargets === 'all') control.reconnect(null);
    else for (const t of reconnectTargets) control.reconnect(t.address);
  }
  for (const [strip, patch] of patches) {
    // 用户明确操作这条灯带时清掉退避，立刻重试，而不是等下一次退避时间
    const entry = control.strips.get(strip.address);
    if (entry) { entry.nextTryAt = 0; entry.backoffMs = 0; }
    control.setStrip(strip.address, patch);
  }

  const targets = patches.length ? patches.map(([s]) => s) : (reconnectTargets && reconnectTargets !== 'all' ? reconnectTargets : strips);
  const expected = new Map(targets.map((s) => [s.address, expectedSig(s.address)]));
  const deadline = Date.now() + APPLY_TIMEOUT_MS;
  let results = [];

  while (true) {
    const snap = control.snapshot();
    results = targets.map((s) => {
      const cur = snap.strips.find((x) => x.address === s.address);
      const prev = before.get(s.address) || { failures: 0, lastErrorAgoMs: null };
      const ok = Boolean(cur && cur.connected && cur.applied && cur.applied === expected.get(s.address));
      if (ok) return { index: s.index, name: s.name, address: s.address, ok: true, error: null };
      if (cur && cur.failures > prev.failures) {
        return { index: s.index, name: s.name, address: s.address, ok: false, error: cur.lastError || '写入失败' };
      }
      return null;
    });
    if (results.every(Boolean)) break;
    if (Date.now() >= deadline) {
      results = results.map((r, i) => r || {
        index: targets[i].index,
        name: targets[i].name,
        address: targets[i].address,
        ok: false,
        error: '写入超时（灯带未响应）',
      });
      break;
    }
    await sleep(100);
  }

  return {
    ok: results.every((r) => r.ok),
    results,
    state: state(),
  };
}

// ---------------------------------------------------------------- 控制指令

async function applyOp(op) {
  const kind = op && op.op;
  switch (kind) {
    case 'setColor': {
      const rgb = parseRgb(op.rgb != null ? op.rgb : (op.hex != null ? op.hex : op.color));
      const level = op.level != null ? parseLevel(op.level) : null;
      const targets = parseTargets(op.targets);
      const patch = { on: true, rgb };
      if (level != null) patch.level = level;
      return applyPatches(targets.map((s) => [s, patch]));
    }
    case 'setBrightness': {
      const level = parseLevel(op.level, 'level');
      const targets = parseTargets(op.targets);
      return applyPatches(targets.map((s) => [s, { on: true, level }]));
    }
    case 'setPower': {
      if (typeof op.on !== 'boolean') throw httpError(400, 'on 要是 true 或 false');
      const targets = parseTargets(op.targets);
      return applyPatches(targets.map((s) => [s, { on: op.on }]));
    }
    case 'setSpeed': {
      const speed = parseSpeed(op.speed);
      const targets = parseTargets(op.targets);
      return applyPatches(targets.map((s) => [s, { speed }]));
    }
    case 'setEffect': {
      const strip = parseSingleTarget(op);
      const effect = resolveEffect(strip.proto, op.effect);
      const patch = { on: true, effect };
      if (op.speed != null) patch.speed = parseSpeed(op.speed);
      return applyPatches([[strip, patch]]);
    }
    case 'reconnect': {
      const targets = parseTargets(op.targets);
      return applyPatches([], targets);
    }
    case 'refresh': {
      // 右上角「重连」：先立刻唤醒全部灯带重连；都在线就马上返回，不扫蓝牙
      for (const s of strips) wakeStrip(s.address);
      control.reconnect(null);
      const waitOnline = async (ms) => {
        const deadline = Date.now() + ms;
        let snap = control.snapshot();
        while (Date.now() < deadline && snap.strips.some((s) => !s.connected)) {
          await sleep(150);
          snap = control.snapshot();
        }
        return snap;
      };
      let snap = await waitOnline(5000);
      let changes = [];
      let scanned = false;
      if (snap.strips.some((s) => !s.connected)) {
        // 还有离线的：先等在跑的扫描结束，再自己扫一次（按广播名改绑 + 唤醒）
        if (scanState.scanning && scanPromise) {
          try { await scanPromise; } catch { /* 忽略失败，后面重试 */ }
          snap = control.snapshot();
        }
        if (snap.strips.some((s) => !s.connected)) {
          scanned = true;
          const out = await runScan({ timeoutMs: 12000 });
          changes = out.changes || [];
          snap = await waitOnline(8000);
        }
      }
      const results = snap.strips.map((s) => {
        const cfg = byAddress.get(s.address) || {};
        const ok = Boolean(s.connected);
        return {
          index: cfg.index || 0,
          name: cfg.name || s.name,
          address: s.address,
          ok,
          error: ok ? null : (s.lastError || '未连接'),
        };
      });
      return {
        ok: results.every((r) => r.ok),
        results,
        changes,
        scanned,
        state: state(),
      };
    }
    default:
      throw httpError(400, `未知操作：${kind}`);
  }
}

// ---------------------------------------------------------------- 扫描与自动改绑

const AUTO_SCAN_INTERVAL_MS = 30000;
const scanState = {
  scanning: false,
  lastAt: 0,
  lastError: null,
  lastFound: 0,
  lastChanges: [],
};
let scanPromise = null;

function wakeStrip(address) {
  const entry = control.strips.get(address);
  if (!entry) return;
  entry.failures = 0;
  entry.backoffMs = 0;
  entry.nextTryAt = 0;
}

async function runScan({ timeoutMs = 12000, auto = false } = {}) {
  if (scanPromise) throw httpError(409, '正在扫描中，请稍候');
  scanState.scanning = true;
  scanPromise = (async () => {
    try {
      const res = await scanDevices({ timeoutMs, log: (m) => log(m) });
      if (!res.ok) {
        scanState.lastAt = Date.now();
        scanState.lastError = res.error || '扫描失败';
        scanState.lastFound = 0;
        scanState.lastChanges = [];
        log(`扫描失败: ${scanState.lastError}`);
        throw httpError(503, `扫描不可用：${scanState.lastError}`);
      }

      const devices = res.devices || [];
      const m = matchStrips(strips, devices);
      const changed = [];
      for (const ch of m.changes) {
        const strip = strips.find((s) => s.index === ch.index);
        if (!strip) continue;
        const old = strip.address;
        strip.address = ch.to;
        rebuildByAddress();
        control.rebind(old, ch.to);
        wakeStrip(ch.to);
        changed.push({ index: strip.index, name: strip.name, from: old, to: ch.to });
        log(`${strip.name} 地址自动更新：${old} -> ${ch.to}`);
      }
      if (changed.length) saveStrips();
      // 没改绑的离线灯带也立刻重试一次（扫描本身会让 Windows 记住这些设备）
      for (const s of strips) wakeStrip(s.address);

      scanState.lastAt = Date.now();
      scanState.lastError = null;
      scanState.lastFound = m.bindings.length;
      scanState.lastChanges = changed;
      log(`扫描完成：发现 ${devices.length} 台设备，匹配 ${m.bindings.length} 条灯带，改绑 ${changed.length} 条${auto ? '（自动）' : ''}`);
      return {
        ok: true,
        found: devices.map((d) => ({
          address: d.address,
          name: d.name || '',
          rssi: d.rssi,
          elk: d.elk === true,
          nameplate: d.nameplate || '',
        })),
        bindings: m.bindings,
        changes: changed,
        unmatched: m.unmatched,
        state: state(),
      };
    } catch (e) {
      if (!e.status) {
        scanState.lastAt = Date.now();
        scanState.lastError = e.message;
      }
      throw e;
    } finally {
      scanState.scanning = false;
      scanPromise = null;
    }
  })();
  return scanPromise;
}

// 离线灯带报"Windows 不认识"或连续失败时，后台自动扫一次（限频）
function checkAutoScan() {
  if (shuttingDown || scanState.scanning) return;
  const snap = control.snapshot();
  const offline = snap.strips.filter((s) => !s.connected);
  if (!offline.length) return;
  if (Date.now() - scanState.lastAt < AUTO_SCAN_INTERVAL_MS) return;
  const need = offline.some((s) => (s.lastError && /not known to Windows/i.test(s.lastError)) || s.failures >= 2);
  if (!need) return;
  runScan({ timeoutMs: 12000, auto: true }).catch((e) => log(`自动扫描未完成: ${e.message}`));
}

// ---------------------------------------------------------------- HTTP

function sendJson(res, status, body) {
  const text = JSON.stringify(body);
  res.writeHead(status, {
    'Content-Type': 'application/json; charset=utf-8',
    'Cache-Control': 'no-store',
    'Content-Length': Buffer.byteLength(text),
  });
  res.end(text);
}

async function readBody(req, limit = 64 * 1024) {
  const chunks = [];
  let size = 0;
  for await (const chunk of req) {
    size += chunk.length;
    if (size > limit) throw httpError(413, '请求体太大');
    chunks.push(chunk);
  }
  if (!chunks.length) return {};
  try {
    return JSON.parse(Buffer.concat(chunks).toString('utf8'));
  } catch {
    throw httpError(400, '请求体不是合法 JSON');
  }
}

const server = http.createServer(async (req, res) => {
  try {
    const url = new URL(req.url || '/', 'http://127.0.0.1');
    const pathname = url.pathname;

    if (pathname === '/api/led/state') {
      if (req.method !== 'GET') return sendJson(res, 405, { ok: false, error: '只支持 GET' });
      return sendJson(res, 200, state());
    }

    if (pathname === '/api/led/control') {
      if (req.method !== 'POST') return sendJson(res, 405, { ok: false, error: '只支持 POST' });
      const body = await readBody(req);
      const out = await applyOp(body);
      return sendJson(res, 200, out);
    }

    if (pathname === '/api/led/scan') {
      if (req.method !== 'POST') return sendJson(res, 405, { ok: false, error: '只支持 POST' });
      const body = await readBody(req);
      const raw = body.timeoutMs != null ? Number(body.timeoutMs) : 12000;
      if (!Number.isFinite(raw)) throw httpError(400, 'timeoutMs 要是数字');
      const timeoutMs = Math.max(4000, Math.min(30000, raw));
      const out = await runScan({ timeoutMs });
      return sendJson(res, 200, out);
    }

    sendJson(res, 404, { ok: false, error: `没有这个接口：${pathname}` });
  } catch (e) {
    const status = e.status || 500;
    if (status >= 500) log('请求失败:', e.stack || e.message);
    try {
      sendJson(res, status, { ok: false, error: e.message });
    } catch { /* 已经发过头了 */ }
  }
});

let shuttingDown = false;
async function shutdown() {
  if (shuttingDown) return;
  shuttingDown = true;
  try { server.close(); } catch { /* ignore */ }
  try { await control.stop(); } catch { /* ignore */ }
  try { await bridge.stop(); } catch { /* ignore */ }
  process.exit(0);
}
process.on('SIGINT', shutdown);
process.on('SIGTERM', shutdown);

control.start();
setInterval(checkAutoScan, 2000);
server.on('error', (e) => {
  log('监听失败:', e.message);
  process.exit(1);
});
server.listen(PORT, HOST, () => {
  log(`已启动：http://${HOST}:${PORT}，${strips.length} 条灯带（${strips.map((s) => `${s.name}=${s.proto}`).join(', ')}）`);
});
