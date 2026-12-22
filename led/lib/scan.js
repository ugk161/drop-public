/**
 * scan.js -- 主动 BLE 扫描（PowerShell 桥做不了的事）。
 *
 * Windows PowerShell 5.1 无法订阅 WinRT 的广播事件，所以扫描交给 Python + bleak
 * （bleak 已内置在 led/vendor/python，Python 解释器优先用本机 DSH 自带的）。
 * 扫描结果同时会让 Windows 记住这些设备，之后 PowerShell 桥就能按地址直连。
 *
 * 两条 MR Star 广播名是 GATT--DEMO，可直接按名字认。
 * ELK 的广播经常不带名字/服务 UUID，所以对"无名、无厂商数据"的匿名设备会再尝试
 * 连上去读 FFF3 铭牌（ELK 的 FFF3 可读，MR 的不可读），用来在 ELK 换地址后认出它。
 */

'use strict';

const fs = require('node:fs');
const path = require('node:path');
const os = require('node:os');
const { spawn } = require('node:child_process');

const MARKER = '###LED_SCAN###';
const VENDOR_DIR = path.join(__dirname, '..', 'vendor', 'python');

function scanProgram(timeoutSeconds, probe) {
  return `
import asyncio, json, sys
try:
    from bleak import BleakScanner, BleakClient
except Exception as exc:
    print(${JSON.stringify(MARKER)} + json.dumps({"error": "bleak unavailable: %s" % exc}))
    sys.exit(0)

FFF0 = "0000fff0-0000-1000-8000-00805f9b34fb"
FFF3 = "0000fff3-0000-1000-8000-00805f9b34fb"

def printable(raw):
    try:
        s = bytes(raw).split(b"\\x00", 1)[0].decode("ascii", "ignore").strip()
    except Exception:
        return ""
    return s if len(s) >= 6 and all(32 <= ord(ch) < 127 for ch in s) else ""

async def probe_elk(addr):
    try:
        async with BleakClient(addr, timeout=6.0) as c:
            if not any(str(s.uuid).lower() == FFF0 for s in c.services):
                return ""
            val = await c.read_gatt_char(FFF3)
            return printable(val)
    except Exception:
        return ""

async def main():
    found = await BleakScanner.discover(timeout=${Number(timeoutSeconds)}, return_adv=True)
    out = []
    for address, pair in found.items():
        device, adv = pair
        out.append({
            "address": address,
            "name": (device.name or getattr(adv, "local_name", None) or "").strip(),
            "rssi": getattr(adv, "rssi", None),
            "service_uuids": [str(u).lower() for u in (getattr(adv, "service_uuids", None) or [])],
            "has_manufacturer": bool(getattr(adv, "manufacturer_data", None)),
        })
    if ${probe ? 'True' : 'False'}:
        cands = [d for d in out if not d["name"] and not d["service_uuids"] and not d["has_manufacturer"]]
        cands.sort(key=lambda d: -(d.get("rssi") or -999))
        for d in cands[:3]:
            plate = await probe_elk(d["address"])
            if plate:
                d["elk"] = True
                d["nameplate"] = plate
    out.sort(key=lambda d: (-(d.get("rssi") or -999), d.get("name") or ""))
    print(${JSON.stringify(MARKER)} + json.dumps(out))

try:
    asyncio.run(main())
except Exception as exc:
    print(${JSON.stringify(MARKER)} + json.dumps({"error": str(exc)}))
`;
}

// 找可用的 Python：LED_PYTHON 环境变量 → DSH 自带运行时 → PATH
function findPython() {
  const candidates = [];
  if (process.env.LED_PYTHON) candidates.push(process.env.LED_PYTHON);

  const runtimes = path.join(os.homedir(), '.dsh', 'dsh-runtimes');
  try {
    for (const entry of fs.readdirSync(runtimes)) {
      candidates.push(path.join(runtimes, entry, 'dependencies', 'python', 'python.exe'));
      candidates.push(path.join(runtimes, entry, 'dependencies', 'python', 'bin', 'python3'));
    }
  } catch { /* 没有 DSH 运行时 */ }

  candidates.push('python.exe', 'python3', 'python');

  for (const candidate of candidates) {
    if (candidate.includes(path.sep) || candidate.includes('/')) {
      if (fs.existsSync(candidate)) return candidate;
      continue;
    }
    return candidate;
  }
  return null;
}

function extractMarked(stdout) {
  for (const line of String(stdout).split(/\r?\n/)) {
    const at = line.indexOf(MARKER);
    if (at < 0) continue;
    const payload = line.slice(at + MARKER.length).trim();
    if (!payload) continue;
    try {
      return JSON.parse(payload);
    } catch {
      return null;
    }
  }
  return null;
}

/**
 * 扫描周围正在广播的 BLE 设备。
 * @param {object} [opts]
 * @param {number} [opts.timeoutMs] 扫描窗口（4000–30000，默认 12000）
 * @param {boolean} [opts.probe] 是否探测匿名设备识别 ELK（默认 true）
 * @param {(msg:string)=>void} [opts.log]
 * @returns {Promise<{ok:boolean, devices:Array, error:string|null, python:string|null}>}
 */
function scanDevices(opts = {}) {
  const windowMs = Math.max(4000, Math.min(30000, opts.timeoutMs || 12000));
  const probe = opts.probe !== false;
  const log = opts.log || (() => {});
  const python = findPython();
  if (!python) {
    return Promise.resolve({ ok: false, devices: [], error: '找不到可用的 Python 解释器', python: null });
  }

  const env = { ...process.env, PYTHONIOENCODING: 'utf-8' };
  const vendored = fs.existsSync(VENDOR_DIR) ? VENDOR_DIR : null;
  if (vendored) {
    env.PYTHONPATH = process.env.PYTHONPATH
      ? vendored + path.delimiter + process.env.PYTHONPATH
      : vendored;
  }

  return new Promise((resolve) => {
    let settled = false;
    let killTimer = null;
    const done = (value) => {
      if (settled) return;
      settled = true;
      if (killTimer) clearTimeout(killTimer);
      resolve(value);
    };

    let proc;
    try {
      proc = spawn(python, ['-c', scanProgram(windowMs / 1000, probe)], {
        windowsHide: true,
        stdio: ['ignore', 'pipe', 'pipe'],
        env,
      });
    } catch (e) {
      return done({ ok: false, devices: [], error: e.message, python });
    }

    killTimer = setTimeout(() => {
      try { proc.kill(); } catch { /* ignore */ }
      done({ ok: false, devices: [], error: `扫描超时（${windowMs + 25000}ms）`, python });
    }, windowMs + 25000);

    let stdout = '';
    let stderr = '';
    proc.stdout.setEncoding('utf8');
    proc.stdout.on('data', (c) => { stdout += c; });
    proc.stderr.setEncoding('utf8');
    proc.stderr.on('data', (c) => { stderr += c; });

    proc.on('error', (e) => done({ ok: false, devices: [], error: e.message, python }));
    proc.on('close', () => {
      const parsed = extractMarked(stdout);
      if (!parsed) {
        const detail = (stderr || stdout).trim().split(/\r?\n/).slice(-3).join(' / ');
        return done({ ok: false, devices: [], error: detail || '扫描没有返回结果', python });
      }
      if (parsed.error) return done({ ok: false, devices: [], error: parsed.error, python });
      log(`扫描到 ${parsed.length} 台广播设备`);
      done({ ok: true, devices: parsed, error: null, python });
    });
  });
}

module.exports = { scanDevices, findPython, MARKER };
