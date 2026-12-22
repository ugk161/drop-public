#!/usr/bin/env node
'use strict';

/*
 * Drop MCP 服务（stdio）
 *
 * 把本机 lansend 的 HTTP 接口包装成 MCP 工具，让 AI 客户端可以读取、发送消息。
 * 零依赖：只用 Node 自带的 fetch / FormData，不需要 npm install，也不需要重编译 Go 程序。
 *
 * 运行前先双击「启动投递.bat」。默认连 http://127.0.0.1:8088（Node 转发层），
 * 也可以用环境变量 DROP_URL 指向 http://127.0.0.1:18088 或局域网里别的机器。
 *
 * stdout 只输出 JSON-RPC，日志一律走 stderr。
 */

const fs = require('fs');
const path = require('path');
const readline = require('readline');
const { Readable } = require('stream');
const { pipeline } = require('stream/promises');

const BASE = (process.env.DROP_URL || 'http://127.0.0.1:8088').replace(/\/+$/, '');
const DEFAULT_UID = process.env.DROP_UID || 'mcp';
const DEVICE = process.env.DROP_DEVICE || 'AI (MCP)';

const log = (...a) => process.stderr.write('[drop-mcp] ' + a.join(' ') + '\n');

// ---------------------------------------------------------------- HTTP

async function request(pathname, init) {
  try {
    return await fetch(BASE + pathname, { ...init, redirect: 'manual' });
  } catch (e) {
    throw new Error(`连不上 Drop 服务（${BASE}）：${e.message}。先双击「启动投递.bat」，或用 DROP_URL 指定地址。`);
  }
}

async function getJSON(pathname) {
  const res = await request(pathname);
  if (!res.ok) throw new Error(`GET ${pathname} 返回 HTTP ${res.status}`);
  return res.json();
}

async function postForm(pathname, body) {
  const res = await request(pathname, { method: 'POST', body });
  // 这几个接口成功后都是 303 跳回首页
  if (res.status !== 303 && res.status !== 200) {
    const msg = (await res.text()).trim();
    throw new Error(`POST ${pathname} 失败（HTTP ${res.status}）：${msg.slice(0, 300)}`);
  }
}

async function allItems() {
  const j = await getJSON('/api/items');
  return Array.isArray(j.items) ? j.items : [];
}

function findItem(items, id) {
  const key = String(id || '').trim();
  return items.find(it => it.id === key) || items.find(it => it.code === key);
}

// 目标已存在时加 " (1)" 后缀，不覆盖旧文件
function uniquePath(dst) {
  if (!fs.existsSync(dst)) return dst;
  const ext = path.extname(dst);
  const base = dst.slice(0, dst.length - ext.length);
  for (let i = 1; ; i++) {
    const p = `${base} (${i})${ext}`;
    if (!fs.existsSync(p)) return p;
  }
}

// ---------------------------------------------------------------- 格式化

function humanSize(n) {
  const unit = 1024;
  if (!n || n < unit) return (n || 0) + ' B';
  const units = ['KB', 'MB', 'GB', 'TB'];
  let v = n;
  let i = -1;
  while (v >= unit && i < units.length - 1) { v /= unit; i++; }
  return v.toFixed(1) + ' ' + units[i];
}

function humanAge(sec) {
  if (!sec || sec < 0) sec = 0;
  if (sec < 60) return sec + ' 秒前';
  if (sec < 3600) return Math.floor(sec / 60) + ' 分钟前';
  if (sec < 86400) return Math.floor(sec / 3600) + ' 小时前';
  return Math.floor(sec / 86400) + ' 天前';
}

function clip(s, n) {
  s = String(s == null ? '' : s).replace(/\s+/g, ' ').trim();
  return s.length > n ? s.slice(0, n) + '…' : s;
}

function describeItem(it) {
  const who = it.uid ? `来自 ${it.uid} · ` : '';
  const head = `${who}${humanAge(it.age)} · ${it.kind === 'text' ? '文字' : humanSize(it.size)}`;
  if (it.kind === 'text') {
    return `#${it.code} [文字] ${head}\n  ${clip(it.content, 200)}`;
  }
  return `#${it.code} [文件] ${head}\n  ${it.name}`;
}

function itemJSON(it) {
  const out = {
    id: it.id, code: it.code, uid: it.uid || '', kind: it.kind, name: it.name,
    size: it.size, age: it.age, time: it.time,
  };
  if (it.kind === 'file') {
    out.downloadUrl = `${BASE}/f/${it.id}`;
    out.inlineUrl = `${BASE}/v/${it.id}`;
  } else {
    out.content = it.content || '';
  }
  return out;
}

const text = t => ({ content: [{ type: 'text', text: t }] });

// ---------------------------------------------------------------- 工具实现

async function listMessages(args) {
  const limit = Math.min(Math.max(parseInt(args.limit, 10) || 20, 1), 200);
  const kind = args.kind === 'text' || args.kind === 'file' ? args.kind : 'all';
  let items = await allItems();
  if (kind !== 'all') items = items.filter(it => it.kind === kind);
  const picked = items.slice(-limit).reverse(); // 新的在前
  if (!picked.length) return text('没有消息。');
  const lines = picked.map(describeItem);
  return text(`共 ${items.length} 条，显示最近 ${picked.length} 条（新的在前）：\n\n` + lines.join('\n\n'));
}

async function getMessage(args) {
  const it = findItem(await allItems(), args.id);
  if (!it) throw new Error(`找不到消息 ${args.id}（可以按编号 code 或 id 查）`);
  return text(JSON.stringify(itemJSON(it), null, 2));
}

async function sendText(args) {
  const body = String(args.text == null ? '' : args.text);
  if (!body.trim()) throw new Error('text 不能为空');
  const uid = String(args.uid || DEFAULT_UID);
  const before = await allItems();
  await postForm('/text', new URLSearchParams({ text: body, uid, dev: DEVICE }));
  const after = await allItems();
  const fresh = after.filter(it => !before.some(b => b.id === it.id));
  // 同时有别的设备在发时，优先认领自己这条
  const it = fresh.find(x => x.kind === 'text' && x.uid === uid)
    || fresh.find(x => x.kind === 'text')
    || fresh[fresh.length - 1];
  return text(it
    ? `已发送，编号 #${it.code}（${it.id}），${humanSize(it.size)}。`
    : '已发送。');
}

async function sendFile(args) {
  const abs = path.resolve(String(args.path || ''));
  let st;
  try {
    st = fs.statSync(abs);
  } catch (e) {
    throw new Error(`读不到文件：${abs}`);
  }
  if (!st.isFile()) throw new Error(`不是文件：${abs}`);
  if (st.size === 0) throw new Error(`文件是空的：${abs}`);
  const name = String(args.name || path.basename(abs));
  const uid = String(args.uid || DEFAULT_UID);

  const before = await allItems();
  const fd = new FormData();
  // openAsBlob 直接按文件流式上传，不把整个文件读进内存
  fd.append('files', await fs.openAsBlob(abs), name);
  fd.append('uid', uid);
  fd.append('dev', DEVICE);
  await postForm('/upload', fd);

  const after = await allItems();
  const fresh = after.filter(it => !before.some(b => b.id === it.id));
  const it = fresh.find(x => x.kind === 'file' && x.name === name && x.uid === uid)
    || fresh.find(x => x.kind === 'file' && x.name === name)
    || fresh[fresh.length - 1];
  return text(it
    ? `已发送文件 ${name}，编号 #${it.code}（${it.id}），${humanSize(it.size)}。`
    : `已发送文件 ${name}（${humanSize(st.size)}）。`);
}

async function deleteMessage(args) {
  const it = findItem(await allItems(), args.id);
  if (!it) throw new Error(`找不到消息 ${args.id}`);
  await postForm('/del/' + encodeURIComponent(it.id), new URLSearchParams());
  return text(`已删除 #${it.code}（${it.name}）。`);
}

async function downloadMessage(args) {
  const it = findItem(await allItems(), args.id);
  if (!it) throw new Error(`找不到消息 ${args.id}`);
  if (it.kind !== 'file') {
    return text(`这条是文字消息，内容：\n\n${it.content || ''}`);
  }
  const dir = path.resolve(String(args.dir || process.env.DROP_DOWNLOAD_DIR || process.cwd()));
  fs.mkdirSync(dir, { recursive: true });
  const safe = path.basename(it.name || it.id);
  const dst = uniquePath(path.join(dir, safe));
  const res = await request('/f/' + encodeURIComponent(it.id));
  if (!res.ok || !res.body) throw new Error(`下载失败：HTTP ${res.status}`);
  // 流式落盘，大文件不占内存
  await pipeline(Readable.fromWeb(res.body), fs.createWriteStream(dst));
  return text(`已保存到 ${dst}（${humanSize(it.size)}）。`);
}

// ---------------------------------------------------------------- 灯带

async function ledState() {
  const j = await getJSON('/api/led/state');
  if (!j || j.ok === false) throw new Error((j && j.error) || '读取灯带状态失败');
  return j;
}

function ledResultLines(out) {
  const lines = (out.results || []).map(r =>
    `  ${r.name}（${r.address}）：${r.ok ? '成功' : '失败 - ' + r.error}`);
  return lines.join('\n');
}

async function ledControl(body) {
  const res = await request('/api/led/control', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(body),
  });
  const raw = await res.text();
  let j;
  try {
    j = JSON.parse(raw);
  } catch {
    throw new Error(`灯带接口返回异常（HTTP ${res.status}）：${raw.slice(0, 200)}`);
  }
  if (!res.ok || (j && j.ok === false && !Array.isArray(j.results))) {
    const errs = ((j && j.results) || []).filter(r => !r.ok).map(r => `${r.name}：${r.error}`);
    throw new Error((j && j.error) || errs.join('；') || `灯带操作失败（HTTP ${res.status}）`);
  }
  return j;
}

function ledTargets(v) {
  if (v == null || v === '') return 'all';
  if (Array.isArray(v)) return v;
  if (typeof v === 'number') return v;
  return String(v).trim();
}

function parseHexColor(v) {
  const s = String(v == null ? '' : v).trim().replace(/^#/, '');
  if (!/^[0-9a-fA-F]{6}$/.test(s)) throw new Error(`颜色格式不对：${v}（要 #RRGGBB）`);
  return parseInt(s, 16);
}

function parsePercent(v, name) {
  const n = Number(v);
  if (!Number.isFinite(n) || n < 0 || n > 100) throw new Error(`${name} 要在 0..100 之间`);
  return n;
}

function protoLabel(p) {
  return p === 'elk' ? 'ELK' : 'MR Star';
}

function findStrip(st, value) {
  const key = String(value == null ? '' : value).trim();
  if (/^\d+$/.test(key)) {
    const hit = st.strips.find(s => s.index === Number(key));
    if (hit) return hit;
  }
  return st.strips.find(s => s.name === key)
    || st.strips.find(s => s.address === key.toUpperCase().replace(/[^0-9A-F:]/g, ''))
    || null;
}

function describeLedState(st) {
  const b = st.bridge || {};
  const online = st.strips.filter(s => s.connected).length;
  const lines = [`蓝牙桥：${b.running ? '运行中' : '未运行'}（在线 ${online}/${st.strips.length}）`];
  for (const s of st.strips) {
    const t = s.target || {};
    const state = s.connected ? '在线' : (s.lastError ? `离线（${s.lastError}）` : '未连接（首次写入时自动连接）');
    const ef = t.effectId != null ? `${t.effectLabel}（id ${t.effectId}）` : '纯色';
    lines.push(`  ${s.index}. ${s.name} [${s.protoLabel}] ${s.address}：${state}`
      + ` · 颜色 ${t.hex} · 亮度 ${Math.round((t.level || 0) * 100)}% · 灯效 ${ef}`
      + (t.on === false ? ' · 已关闭' : ''));
  }
  return lines.join('\n');
}

async function ledListStrips() {
  return text(describeLedState(await ledState()));
}

async function ledListEffects(args) {
  const st = await ledState();
  const want = String(args.proto || '').trim().toLowerCase();
  const keys = !want ? ['mrstar', 'elk']
    : (want === 'elk') ? ['elk']
      : (want === 'mrstar' || want === 'mr' || want === 'mr star') ? ['mrstar']
        : null;
  if (!keys) throw new Error('proto 只能是 mrstar 或 elk');
  const parts = [];
  for (const k of keys) {
    const list = (st.effects && st.effects[k]) || [];
    parts.push(`${protoLabel(k)}（${list.length} 项，id 中文名 / 英文名）：\n`
      + list.map(e => `  ${e.id}  ${e.cn} / ${e.name}`).join('\n'));
  }
  return text(parts.join('\n\n'));
}

async function ledSetColor(args) {
  const rgb = parseHexColor(args.color);
  const body = { op: 'setColor', targets: ledTargets(args.targets), rgb };
  if (args.brightness != null) body.level = parsePercent(args.brightness, 'brightness') / 100;
  const out = await ledControl(body);
  const bad = (out.results || []).filter(r => !r.ok).length;
  return text(`颜色 #${rgb.toString(16).padStart(6, '0')} 已下发：\n${ledResultLines(out)}`
    + (bad ? `\n（${bad} 条灯带未确认，见上）` : ''));
}

async function ledSetBrightness(args) {
  const level = parsePercent(args.brightness, 'brightness') / 100;
  const out = await ledControl({ op: 'setBrightness', targets: ledTargets(args.targets), level });
  const bad = (out.results || []).filter(r => !r.ok).length;
  return text(`亮度 ${Math.round(level * 100)}% 已下发：\n${ledResultLines(out)}`
    + (bad ? `\n（${bad} 条灯带未确认，见上）` : ''));
}

async function ledSetSpeed(args) {
  const speed = parsePercent(args.speed, 'speed');
  const out = await ledControl({ op: 'setSpeed', targets: ledTargets(args.targets), speed });
  const bad = (out.results || []).filter(r => !r.ok).length;
  return text(`速度 ${speed} 已下发：\n${ledResultLines(out)}`
    + (bad ? `\n（${bad} 条灯带未确认，见上）` : ''));
}

async function ledSetEffect(args) {
  const st = await ledState();
  const strip = findStrip(st, args.strip != null ? args.strip : args.target);
  if (!strip) throw new Error(`找不到灯带 ${args.strip != null ? args.strip : args.target}（可用 1/2/3、名称或地址）`);
  let id = null;
  let label = '纯色（无灯效）';
  if (args.effect != null && String(args.effect).trim() !== '') {
    const list = (st.effects && st.effects[strip.proto]) || [];
    const raw = String(args.effect).trim();
    let hit = null;
    if (/^\d+$/.test(raw)) {
      hit = list.find(e => e.id === Number(raw));
    } else {
      hit = list.find(e => e.cn === raw)
        || list.find(e => e.name.toLowerCase() === raw.toLowerCase())
        || list.find(e => e.label === raw);
    }
    if (!hit) {
      throw new Error(`找不到 ${strip.protoLabel} 灯效「${raw}」；可用 drop_led_list_effects 查看 ${strip.protoLabel} 的灯效表`);
    }
    id = hit.id;
    label = `${hit.cn}（id ${hit.id}）`;
  }
  const out = await ledControl({ op: 'setEffect', target: strip.index, effect: id });
  const bad = (out.results || []).filter(r => !r.ok).length;
  return text(`「${strip.name}」（${strip.protoLabel}）灯效设为 ${label}：\n${ledResultLines(out)}`
    + (bad ? '\n（写入未确认，见上）' : ''));
}

async function ledPower(args) {
  if (typeof args.on !== 'boolean') throw new Error('on 要是 true 或 false');
  const out = await ledControl({ op: 'setPower', targets: ledTargets(args.targets), on: args.on });
  const bad = (out.results || []).filter(r => !r.ok).length;
  return text(`${args.on ? '开灯' : '关灯'}指令已下发：\n${ledResultLines(out)}`
    + (bad ? `\n（${bad} 条灯带未确认，见上）` : ''));
}

async function ledScan(args) {
  const timeoutMs = args.timeoutMs != null ? Number(args.timeoutMs) : 12000;
  if (!Number.isFinite(timeoutMs)) throw new Error('timeoutMs 要是数字');
  const res = await request('/api/led/scan', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ timeoutMs }),
  });
  const raw = await res.text();
  let j;
  try {
    j = JSON.parse(raw);
  } catch {
    throw new Error(`扫描接口返回异常（HTTP ${res.status}）：${raw.slice(0, 200)}`);
  }
  if (!res.ok || j.ok === false) throw new Error(j.error || `扫描失败（HTTP ${res.status}）`);
  const lines = [];
  const found = j.found || [];
  lines.push(`扫描到 ${found.length} 台广播设备：`);
  for (const d of found) {
    const who = (j.bindings || []).find(b => b.address === d.address);
    const label = d.name || (d.nameplate ? `无名（铭牌 ${d.nameplate}）` : '(无名)');
    lines.push(`  ${d.address}  ${label}  RSSI ${d.rssi != null ? d.rssi : '-'}${who ? '  -> ' + who.name : ''}`);
  }
  const changes = j.changes || [];
  if (changes.length) {
    lines.push('已自动更新地址并写回配置：');
    for (const c of changes) lines.push(`  ${c.name}：${c.from || '(空)'} -> ${c.to}`);
  } else {
    lines.push('灯带地址没有变化。');
  }
  if (j.state) lines.push('', describeLedState(j.state));
  return text(lines.join('\n'));
}

// ---------------------------------------------------------------- 工具表

const TOOLS = [
  {
    name: 'drop_list_messages',
    description: '读取 Drop（局域网投递）最近的消息列表，文字消息带摘要。',
    inputSchema: {
      type: 'object',
      properties: {
        limit: { type: 'number', description: '最多返回几条，默认 20，最大 200' },
        kind: { type: 'string', enum: ['all', 'text', 'file'], description: '只看文字或只看文件' },
      },
    },
  },
  {
    name: 'drop_get_message',
    description: '按编号（#123456）或 id 读取单条消息；文字返回全文，文件返回下载地址。',
    inputSchema: {
      type: 'object',
      properties: { id: { type: 'string', description: '消息编号 code 或 id' } },
      required: ['id'],
    },
  },
  {
    name: 'drop_send_text',
    description: '往 Drop 里发一条文字消息，所有打开页面的设备都能看到。',
    inputSchema: {
      type: 'object',
      properties: {
        text: { type: 'string', description: '要发送的文字' },
        uid: { type: 'string', description: '发送方标识，默认 mcp' },
      },
      required: ['text'],
    },
  },
  {
    name: 'drop_send_file',
    description: '把本机文件投递到 Drop（不限制大小，只受磁盘剩余空间约束）。',
    inputSchema: {
      type: 'object',
      properties: {
        path: { type: 'string', description: '本机文件绝对路径' },
        name: { type: 'string', description: '投递后显示的文名，默认用原文件名' },
        uid: { type: 'string', description: '发送方标识，默认 mcp' },
      },
      required: ['path'],
    },
  },
  {
    name: 'drop_delete_message',
    description: '删除一条消息，连同服务器上的文件。',
    inputSchema: {
      type: 'object',
      properties: { id: { type: 'string', description: '消息编号 code 或 id' } },
      required: ['id'],
    },
  },
  {
    name: 'drop_download_message',
    description: '把某条文件消息下载到本机目录；文字消息直接返回内容。',
    inputSchema: {
      type: 'object',
      properties: {
        id: { type: 'string', description: '消息编号 code 或 id' },
        dir: { type: 'string', description: '保存目录，默认当前目录' },
      },
      required: ['id'],
    },
  },
  {
    name: 'drop_led_list_strips',
    description: '查看三条 BLE 灯带的连接状态、当前颜色/亮度/灯效，以及蓝牙桥状态。',
    inputSchema: { type: 'object', properties: {} },
  },
  {
    name: 'drop_led_list_effects',
    description: '列出灯带支持的灯效表（MR Star 62 项 / ELK 29 项，两套编号互不相通）。',
    inputSchema: {
      type: 'object',
      properties: {
        proto: { type: 'string', enum: ['mrstar', 'elk'], description: '只看某个协议的灯效；不传则两张表都返回' },
      },
    },
  },
  {
    name: 'drop_led_set_color',
    description: '设置灯带颜色（可选同时设置亮度）。可指定全部灯带或其中几条。',
    inputSchema: {
      type: 'object',
      properties: {
        color: { type: 'string', description: '颜色，如 #2255ff 或 2255ff' },
        targets: { description: '灯带：默认 "all"，可传 [1,2,3]、单个编号 1/2/3、灯带名称或地址' },
        brightness: { type: 'number', description: '可选，亮度 0-100' },
      },
      required: ['color'],
    },
  },
  {
    name: 'drop_led_set_brightness',
    description: '设置灯带亮度（0-100）。',
    inputSchema: {
      type: 'object',
      properties: {
        brightness: { type: 'number', description: '亮度 0-100' },
        targets: { description: '灯带：默认 "all"，可传 [1,2,3]、单个编号、名称或地址' },
      },
      required: ['brightness'],
    },
  },
  {
    name: 'drop_led_set_effect',
    description: '给某一条灯带设置灯效（灯效编号按协议各自独立，只能单条设置）；effect 传 null 或空可取消灯效恢复纯色。',
    inputSchema: {
      type: 'object',
      properties: {
        strip: { description: '灯带编号 1/2/3、名称或 BLE 地址' },
        effect: { description: '该协议灯效的 id（数字）或中文名；null/空 = 取消灯效' },
      },
      required: ['strip', 'effect'],
    },
  },
  {
    name: 'drop_led_set_speed',
    description: '设置灯带动画速度（0-100）。',
    inputSchema: {
      type: 'object',
      properties: {
        speed: { type: 'number', description: '速度 0-100' },
        targets: { description: '灯带：默认 "all"，可传 [1,2,3]、单个编号、名称或地址' },
      },
      required: ['speed'],
    },
  },
  {
    name: 'drop_led_power',
    description: '开灯或关灯。',
    inputSchema: {
      type: 'object',
      properties: {
        on: { type: 'boolean', description: 'true 开灯，false 关灯' },
        targets: { description: '灯带：默认 "all"，可传 [1,2,3]、单个编号、名称或地址' },
      },
      required: ['on'],
    },
  },
  {
    name: 'drop_led_scan',
    description: '主动扫描附近 BLE 灯带，按广播名（GATT--DEMO / ELK-BLEDOM）匹配并自动更新变化的地址。',
    inputSchema: {
      type: 'object',
      properties: {
        timeoutMs: { type: 'number', description: '扫描时长（4000-30000 毫秒，默认 12000）' },
      },
    },
  },
];

const HANDLERS = {
  drop_list_messages: listMessages,
  drop_get_message: getMessage,
  drop_send_text: sendText,
  drop_send_file: sendFile,
  drop_delete_message: deleteMessage,
  drop_download_message: downloadMessage,
  drop_led_list_strips: ledListStrips,
  drop_led_list_effects: ledListEffects,
  drop_led_set_color: ledSetColor,
  drop_led_set_brightness: ledSetBrightness,
  drop_led_set_effect: ledSetEffect,
  drop_led_set_speed: ledSetSpeed,
  drop_led_power: ledPower,
  drop_led_scan: ledScan,
};

// ---------------------------------------------------------------- JSON-RPC

function send(msg) {
  process.stdout.write(JSON.stringify(msg) + '\n');
}

function reply(id, result) {
  send({ jsonrpc: '2.0', id, result });
}

function fail(id, code, message) {
  send({ jsonrpc: '2.0', id, error: { code, message } });
}

async function handle(msg) {
  const { id, method, params } = msg;

  switch (method) {
    case 'initialize':
      return reply(id, {
        protocolVersion: (params && params.protocolVersion) || '2024-11-05',
        capabilities: { tools: {} },
        serverInfo: { name: 'drop-mcp', version: '1.0.0' },
      });

    case 'ping':
      return reply(id, {});

    case 'tools/list':
      return reply(id, { tools: TOOLS });

    case 'tools/call': {
      const name = params && params.name;
      const fn = HANDLERS[name];
      if (!fn) return fail(id, -32602, `未知工具：${name}`);
      try {
        return reply(id, await fn((params && params.arguments) || {}));
      } catch (e) {
        log(name, '失败:', e.message);
        return reply(id, { content: [{ type: 'text', text: e.message }], isError: true });
      }
    }

    default:
      // notifications（没有 id）不需要回复
      if (id === undefined || id === null) return;
      return fail(id, -32601, `不支持的方法：${method}`);
  }
}

const rl = readline.createInterface({ input: process.stdin });
let busy = 0;
let closed = false;
function exitWhenIdle() {
  if (closed && busy === 0) process.exit(0);
}
rl.on('line', line => {
  line = line.trim();
  if (!line) return;
  let msg;
  try {
    msg = JSON.parse(line);
  } catch (e) {
    return fail(null, -32700, 'JSON 解析失败');
  }
  busy++;
  Promise.resolve(handle(msg)).catch(e => {
    log('处理失败:', e.stack || e.message);
    if (msg && msg.id !== undefined) fail(msg.id, -32603, e.message);
  }).finally(() => {
    busy--;
    exitWhenIdle();
  });
});
// stdin 关了也要把手上这条处理完再退出（管道式调用会立刻关 stdin）
rl.on('close', () => {
  closed = true;
  exitWhenIdle();
});

log(`已启动，后端 ${BASE}`);
