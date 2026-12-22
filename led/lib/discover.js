/**
 * discover.js -- 把扫描结果按"广播名 + 上次地址"匹配到配置里的三条灯带。
 * 纯函数，方便单测；不碰蓝牙、不碰文件。
 */

'use strict';

function normAddr(v) {
  return String(v || '').trim().toUpperCase();
}

// 一条扫描设备是否符合某条灯带的识别规则
function matchesStrip(strip, device) {
  const want = String(strip.match || '').trim().toLowerCase();
  if (want && device.name.toLowerCase() === want) return true;
  if (strip.proto === 'elk') {
    // ELK 广播经常不带名字：探测读到铭牌、广播名带 ELK、或广告了 FFF0 服务都算
    if (device.elk === true) return true;
    if (device.name.toUpperCase().includes('ELK')) return true;
    if ((device.service_uuids || []).some((u) => String(u).toLowerCase().includes('fff0'))) return true;
  }
  return false;
}

/**
 * @param {Array<{index:number,name:string,address:string,proto:string,match?:string}>} strips
 * @param {Array<{address:string,name?:string,rssi?:number,service_uuids?:string[],elk?:boolean,nameplate?:string}>} devices
 * @returns {{bindings:Array, changes:Array, unmatched:Array}}
 */
function matchStrips(strips, devices) {
  const seen = new Set();
  const candidates = [];
  for (const d of Array.isArray(devices) ? devices : []) {
    const address = normAddr(d && d.address);
    if (!address || seen.has(address)) continue;
    seen.add(address);
    candidates.push({
      address,
      name: String((d && d.name) || '').trim(),
      rssi: typeof (d && d.rssi) === 'number' ? d.rssi : -999,
      service_uuids: Array.isArray(d && d.service_uuids) ? d.service_uuids : [],
      elk: Boolean(d && d.elk),
      nameplate: (d && d.nameplate) || '',
    });
  }

  const binding = new Map(); // index -> candidate
  const claimed = new Set(); // addresses already assigned

  // 第一轮：旧地址还在广播里就保持不变（两条同名 MR 灯带靠这一步区分）
  for (const s of strips) {
    const old = normAddr(s.address);
    if (!old) continue;
    const hit = candidates.find((d) => d.address === old && !claimed.has(d.address));
    if (hit) {
      binding.set(s.index, hit);
      claimed.add(hit.address);
    }
  }

  // 第二轮：没匹配上的按广播名/协议特征找，多台候选时取信号最强的
  for (const s of strips) {
    if (binding.has(s.index)) continue;
    const matches = candidates
      .filter((d) => !claimed.has(d.address) && matchesStrip(s, d))
      .sort((a, b) => b.rssi - a.rssi);
    if (!matches.length) continue;
    binding.set(s.index, matches[0]);
    claimed.add(matches[0].address);
  }

  const bindings = [];
  const changes = [];
  const unmatched = [];
  for (const s of strips) {
    const hit = binding.get(s.index);
    if (!hit) {
      unmatched.push({ index: s.index, name: s.name, match: s.match || null });
      continue;
    }
    const from = normAddr(s.address);
    const changed = hit.address !== from;
    if (changed) {
      changes.push({ index: s.index, name: s.name, from, to: hit.address });
    }
    bindings.push({
      index: s.index,
      name: s.name,
      address: hit.address,
      deviceName: hit.name || hit.nameplate || '',
      rssi: hit.rssi,
      changed,
    });
  }

  return { bindings, changes, unmatched };
}

module.exports = { matchStrips, normAddr };
