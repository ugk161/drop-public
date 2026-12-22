/**
 * LedControl -- the connection supervisor and control plane.
 *
 * WHY THIS EXISTS
 *
 * The first version wrote to the strips straight from the DSH event handlers: each
 * state change fired frames, and nothing owned the links between changes. That is
 * fine for a lamp you look at once, and wrong for a status light, which is idle
 * most of the time and must still be there when it matters.
 *
 * Three concrete failures came out of that shape:
 *
 *  1. NO OWNER OF THE LINK. A strip drops an idle BLE link after a few minutes.
 *     Because a status light is idle between turns, nothing noticed, and the next
 *     turn either wrote into a dead handle or paid a full rediscovery first.
 *  2. NO RECOVERY. If a strip was switched off at the wall (or powered on after the
 *     PC), nothing ever tried again. The only fix was restarting DSH.
 *  3. TWO WRITERS. The agent events and any manual control would race, and the last
 *     frame to land won -- so a manual colour could be silently overwritten, or the
 *     DSH state could be lost to a stale manual write.
 *
 * So one object owns every strip, and everything else only ever states an INTENT:
 *
 *   panel/RPC   -> setStrip(address, {...})  (manual control of one strip)
 *
 * A single pump then reconciles intent to hardware on a fixed tick:
 *
 *   target = strip.override ?? neutral
 *   write when  target != applied        (a real change)
 *           or  now - lastWrite >= keepAliveMs   (a refresh that holds the link up)
 *           or  the strip is due for a retry     (it was unreachable)
 *
 * The keepalive write is the piece that makes "always connected" true rather than
 * aspirational: the link is touched on a schedule shorter than the peripheral's own
 * idle timeout, so it is never dropped in the first place. It doubles as
 * self-healing -- a frame lost to a transient radio hiccup is re-sent within one
 * period -- and as the liveness probe: a write that fails is exactly how the
 * supervisor learns a strip went away, which starts the backoff reconnect.
 *
 * Writes are serialised on purpose. The strips share one radio, and the previous
 * version showed that concurrent discovery attempts interfere: one strip's
 * "characteristic FFF3 not present" was really another strip's half-open link.
 */

'use strict'

const { PROTO, render, renderKeepAlive, resolveNativeEffect, effectsFor } = require('./protocols')

const DEFAULTS = {
  /** 没设置任何颜色时，中性色的亮度（0..1）。 */
  idleLevel: 0.08,
  /** How long a link may go untouched before it is refreshed. Must stay well below
   *  the bridge's idle-disconnect timeout, or the strip is dropped instead. */
  keepAliveMs: 20000,
  /** Reconnect backoff for an unreachable strip: 1s, 2s, 4s ... capped. */
  retryMinMs: 1000,
  retryMaxMs: 30000,
  /** Reconciliation granularity. */
  tickMs: 1000,
  /** Bridge-side stale-handle safety net; the keepalive is the real defence. */
  idleDisconnectSeconds: 180,
  /** 速度 0..100；null 表示不改灯带自己的速度。 */
  speed: null,
  /** How many log lines the panel can see. */
  logLines: 120,
}

const PROTO_LABELS = { [PROTO.MR]: 'MR Star', [PROTO.ELK]: 'ELK' }

function hex(rgb) {
  return `#${(rgb >>> 0).toString(16).padStart(6, '0').slice(-6)}`
}

/**
 * Friendly name for a native effect id, looked up in that protocol's OWN list.
 *
 * An id is meaningless across the two families, so this must never consult the other
 * list -- MR Star's 10 and ELK's 10 are unrelated effects.
 */
function effectLabelFor(proto, id) {
  if (id == null) return null
  const hit = effectsFor(proto).find((e) => e.id === id)
  return hit ? hit.cn : `#${id}`
}

function nowMs() {
  return Date.now()
}

const sleep = (ms) => new Promise((r) => setTimeout(r, ms))

class LedControl {
  /**
   * @param {object} opts
   * @param {import('./ble').BleBridge} opts.bridge
   * @param {Array<{address:string, proto:string, name:string}>} opts.strips
   * @param {(msg:string)=>void} [opts.log]
   * @param {(msg:string)=>void} [opts.debug]
   */
  constructor(opts = {}) {
    this.cfg = { ...DEFAULTS, ...opts.config }
    this.bridge = opts.bridge
    this.log = opts.log || (() => {})
    this.debug = opts.debug || (() => {})

    this.stopped = false
    this.pumpRunning = false
    this.wake = null

    /** @type {Map<string, object>} */
    this.strips = new Map()
    for (const s of opts.strips || []) {
      this.strips.set(s.address, {
        address: s.address,
        proto: s.proto,
        name: s.name,
        /** Manual override; null means "use the neutral default". */
        override: s.override || null,
        /** Signature of the last successful write, for change detection. */
        applied: null,
        target: null,
        connected: false,
        lastOkAt: 0,
        lastErrorAt: 0,
        lastError: null,
        writes: 0,
        failures: 0,
        backoffMs: 0,
        nextTryAt: 0,
        lastWriteAt: 0,
      })
    }

    this.startedAt = nowMs()
    this.bridgeExits = 0
    this.bridgeRestartAt = 0
    this.bridgeRestartDelay = 1000
    this.bridgeLastError = null
    /** @type {string[]} */
    this.lines = []
    this.logSequence = 0

    // Subscribing here rather than in index.js keeps the supervisor self-contained:
    // knowing that the bridge died is a supervision concern, and a caller that
    // forgot to wire it would leave the strips silently unmanaged.
    if (typeof this.bridge.onExit === 'function') {
      this._offBridgeExit = this.bridge.onExit(() => {
        this.bridgeExits += 1
        this.note('蓝牙桥进程退出，监管将自动重启它')
        this.kick()
      })
    }
  }

  // ------------------------------------------------------------------ logging

  /** Ring-buffered so the panel can show recent history without unbounded growth. */
  note(message) {
    this.logSequence += 1
    const line = { seq: this.logSequence, at: nowMs(), text: message }
    this.lines.push(line)
    if (this.lines.length > this.cfg.logLines) this.lines.splice(0, this.lines.length - this.cfg.logLines)
    this.debug(message)
    return line
  }

  // ------------------------------------------------------------------- intent

  /** Manual intent for one strip. `patch === null` returns it to the neutral default. */
  setStrip(address, patch) {
    const entry = this._entry(address)
    if (!entry) return null
    if (patch === null) {
      entry.override = null
      this.note(`${entry.name} 恢复跟随全局`)
    } else {
      entry.override = { ...(entry.override || {}), ...patch }
      this.note(`${entry.name} 单独设置 ${JSON.stringify(patch)}`)
    }
    this.kick()
    return this.snapshot()
  }

  /** Force an immediate rewrite, and drop the cached handle first. */
  reconnect(address) {
    const entries = address ? [this._entry(address)].filter(Boolean) : [...this.strips.values()]
    for (const e of entries) {
      e.applied = null
      e.nextTryAt = 0
      e.backoffMs = 0
      e.connected = false
    }
    this.note(`强制重连: ${entries.map((e) => e.name).join(', ') || '(无)'}`)
    this.kick()
    return this.snapshot()
  }

  /** Rebind a strip to a different BLE address (ELK random addresses change on power cycle). */
  rebind(fromAddress, toAddress) {
    const entry = this._entry(fromAddress)
    if (!entry) return null
    const next = String(toAddress).trim().toUpperCase()
    this.strips.delete(entry.address)
    this.note(`${entry.name} 地址 ${entry.address} -> ${next}`)
    entry.address = next
    entry.applied = null
    entry.connected = false
    entry.failures = 0
    entry.backoffMs = 0
    entry.nextTryAt = 0
    this.strips.set(next, entry)
    this.kick()
    return this.snapshot()
  }

  _entry(address) {
    const key = String(address || '').trim().toUpperCase()
    return this.strips.get(key) || null
  }

  _neutral() {
    return { on: true, rgb: 0x101010, level: this.cfg.idleLevel ?? 0.08, effect: null, speed: this.cfg.speed }
  }

  /**
   * Resolve one strip's target.
   *
   * An effect can only arrive from a per-strip override (config or the panel), and it
   * is resolved against THAT protocol's own list -- the two lists share no numbering,
   * so a value that is not in the strip's list resolves to "no effect" rather than
   * being sent as a meaningless id.
   */
  targetFor(entry) {
    const merged = { ...this._neutral(), ...(entry.override || {}) }
    const wanted = merged.effect ?? null
    const native = resolveNativeEffect(wanted, entry.proto)
    return {
      on: merged.on !== false,
      rgb: merged.rgb >>> 0,
      level: Math.max(0, Math.min(1, Number(merged.level ?? 0.1))),
      speed: merged.speed == null ? null : Number(merged.speed),
      effectWanted: wanted,
      effectId: native,
      // A value that is not in this protocol's list is reported rather than silently
      // dropped, so the panel can say so instead of looking like it worked.
      effectUnknown: wanted != null && native == null,
    }
  }

  static signature(target) {
    return [target.on ? 1 : 0, target.rgb, target.level, target.effectId ?? '-', target.speed ?? '-'].join('|')
  }

  // --------------------------------------------------------------------- pump

  /** Interrupt the current tick so the panel feels immediate. */
  kick() {
    if (this.wake) {
      const wake = this.wake
      this.wake = null
      wake()
    }
  }

  start() {
    if (this.pumpRunning) return
    this.pumpRunning = true
    this.note(`监管启动：${this.strips.size} 根灯带，保活 ${this.cfg.keepAliveMs / 1000}s，`
      + `巡检 ${this.cfg.tickMs}ms，断线退避 ${this.cfg.retryMinMs}-${this.cfg.retryMaxMs}ms`)
    this._pump().catch((e) => this.note(`监管循环异常退出: ${e.message}`))
  }

  async stop() {
    this.stopped = true
    this.kick()
    // Wait briefly for an in-flight write so the strips are not left mid-sequence.
    for (let i = 0; i < 30 && this.pumpRunning; i++) await sleep(50)
  }

  async _pump() {
    try {
      while (!this.stopped) {
        let worked = false
        try {
          worked = await this._step()
        } catch (e) {
          this.note(`监管步骤失败: ${e.message}`)
          await sleep(500)
        }
        if (this.stopped) break
        if (worked) continue
        await this._idleWait()
      }
    } finally {
      this.pumpRunning = false
    }
  }

  /**
   * Sleep until the next tick, or until `kick()` wakes us early.
   *
   * The timer is deliberately NOT unref'd. This
   * is the supervisor's heartbeat: while the plugin is mounted the strips must keep
   * being refreshed, and an unref'd timer would let the loop go quiet whenever
   * nothing else happened to be pending. Disposal stops it explicitly, so it cannot
   * hold a shutting-down process open.
   */
  _idleWait() {
    return new Promise((resolve) => {
      let done = false
      const finish = () => {
        if (done) return
        done = true
        clearTimeout(timer)
        this.wake = null
        resolve()
      }
      const timer = setTimeout(finish, this.cfg.tickMs)
      this.wake = finish
    })
  }

  /** One pass: make sure the bridge lives, then service at most one due strip. */
  async _step() {
    // Nothing configured means nothing to refresh: do not spawn PowerShell at all.
    // A user who has not filled in `strips` yet should not pay for a bridge process.
    if (this.strips.size === 0) return false

    const bridge = await this._ensureBridge()
    if (!bridge) return false

    const entry = this._nextDue()
    if (!entry) return false
    await this._apply(entry)
    return true
  }

  /**
   * Respawn the PowerShell bridge if it died.
   *
   * The bridge is a child process holding every GATT handle; if it exits, the links
   * are gone. Nothing else in DSH would restart it, so the supervisor does, with
   * backoff so a permanently broken environment (no Bluetooth radio) cannot turn
   * into a spawn loop.
   */
  async _ensureBridge() {
    if (this.bridge.running) {
      this.bridgeRestartDelay = 1000
      return true
    }
    const now = nowMs()
    if (now < this.bridgeRestartAt) return false
    try {
      await this.bridge.start()
      this.bridgeLastError = null
      this.note('蓝牙桥已启动')
      this.bridgeRestartDelay = 1000
      this.bridgeRestartAt = 0
      return true
    } catch (e) {
      this.bridgeLastError = e.message
      this.bridgeRestartAt = now + this.bridgeRestartDelay
      this.bridgeRestartDelay = Math.min(this.bridgeRestartDelay * 2, this.cfg.retryMaxMs)
      this.note(`蓝牙桥启动失败：${e.message}（${Math.round((this.bridgeRestartAt - now) / 1000)}s 后重试）`)
      return false
    }
  }

  /** The strip that most needs attention: a real change first, then a keepalive. */
  _nextDue() {
    const now = nowMs()
    let best = null
    let bestScore = -1
    for (const entry of this.strips.values()) {
      const target = this.targetFor(entry)
      const sig = LedControl.signature(target)
      entry.target = target
      const changed = sig !== entry.applied
      const stale = now - entry.lastWriteAt >= this.cfg.keepAliveMs
      const due = now >= entry.nextTryAt
      if (!due) continue
      // A change on an online strip is most urgent; its keepalive next; a strip that
      // has never been tried comes next; strips already known to be unreachable are
      // retried on their own backoff schedule at the lowest priority, so a strip that
      // is switched off cannot starve commands meant for the others.
      let score = -1
      if (entry.connected) {
        if (changed) score = 5
        else if (stale) score = 4
      } else {
        score = entry.failures === 0 ? 3 : 1
      }
      if (score > bestScore) {
        bestScore = score
        best = entry
      }
    }
    return best
  }

  /** Write one strip's target, and record everything the panel needs to show. */
  async _apply(entry) {
    const target = entry.target || this.targetFor(entry)
    const sig = LedControl.signature(target)
    const effect = {
      on: target.on,
      rgb: target.rgb,
      level: target.level,
      speed: target.speed,
      effect: target.effectId,
    }
    // 目标没变、链路也在线：这是保活，只发最小的一帧，别重发开关帧免得灯带闪一下
    const steady = entry.connected && entry.applied === sig
    const frames = steady ? renderKeepAlive(entry.proto, effect) : render(entry.proto, effect)
    let ok = true
    let error = null
    for (const frame of frames) {
      try {
        const res = await this.bridge.send(entry.address, frame)
        if (!res || res.ok === false || (res.result && res.result.status !== 'Success')) {
          ok = false
          error = (res && (res.error || (res.result && res.result.status))) || '写入未确认'
          break
        }
      } catch (e) {
        ok = false
        error = e.message
        break
      }
    }

    const at = nowMs()
    if (ok) {
      const first = !entry.connected || entry.applied === null
      entry.connected = true
      entry.lastOkAt = at
      entry.lastWriteAt = at
      entry.applied = sig
      entry.writes += 1
      entry.failures = 0
      entry.backoffMs = 0
      entry.nextTryAt = 0
      entry.lastError = null
      if (first) {
        this.note(`${entry.name} 已连接 ${entry.address}（${PROTO_LABELS[entry.proto] || entry.proto}）`)
      }
      if (target.effectUnknown) {
        // A value that is not in this strip's own list. Say so once per target rather
        // than on every keepalive, and keep the colour -- never send a bogus id.
        if (entry.appliedUnknown !== sig) {
          entry.appliedUnknown = sig
          this.note(`${entry.name} 的灯效「${target.effectWanted}」不在 ${PROTO_LABELS[entry.proto] || entry.proto} 的列表里，保持纯色`)
        }
      } else {
        entry.appliedUnknown = null
      }
    } else {
      const wasConnected = entry.connected
      entry.connected = false
      entry.lastErrorAt = at
      entry.lastError = error
      entry.failures += 1
      entry.lastWriteAt = at
      entry.backoffMs = entry.backoffMs ? Math.min(entry.backoffMs * 2, this.cfg.retryMaxMs) : this.cfg.retryMinMs
      entry.nextTryAt = at + entry.backoffMs
      if (wasConnected) {
        this.note(`${entry.name} 掉线：${error}（${entry.backoffMs / 1000}s 后重连）`)
      } else if (entry.failures === 1 || entry.failures % 10 === 0) {
        this.note(`${entry.name} 仍不可达：${error}（已重试 ${entry.failures} 次）`)
      }
      // A failed handle is worse than no handle: release it so the retry
      // rediscovers services instead of writing into a dead connection.
      try { await this.bridge.forget(entry.address) } catch { /* bridge may be gone */ }
    }
    entry.lastWriteAt = at
  }

  // ----------------------------------------------------------------- snapshot

  /** Everything the panel renders, in one JSON-safe object. */
  snapshot() {
    const now = nowMs()
    const strips = []
    for (const entry of this.strips.values()) {
      const target = this.targetFor(entry)
      strips.push({
        address: entry.address,
        name: entry.name,
        proto: entry.proto,
        protoLabel: PROTO_LABELS[entry.proto] || entry.proto,
        connected: entry.connected,
        override: entry.override,
        following: entry.override == null,
        target: {
          on: target.on,
          rgb: target.rgb,
          hex: hex(target.rgb),
          level: target.level,
          speed: target.speed,
          // Per-strip effect, in this protocol's own numbering. `effectLabel` is the
          // friendly name from that strip's own list, so the panel never has to guess
          // what an id means -- the other protocol's ids mean nothing here.
          effectId: target.effectId,
          effectLabel: effectLabelFor(entry.proto, target.effectId),
          effectWanted: target.effectWanted,
          effectUnknown: target.effectUnknown,
        },
        applied: entry.applied,
        lastOkAgoMs: entry.lastOkAt ? now - entry.lastOkAt : null,
        lastError: entry.lastError,
        lastErrorAgoMs: entry.lastErrorAt ? now - entry.lastErrorAt : null,
        writes: entry.writes,
        failures: entry.failures,
        backoffMs: entry.backoffMs,
        retryInMs: entry.nextTryAt > now ? entry.nextTryAt - now : 0,
      })
    }
    return {
      now,
      uptimeMs: now - this.startedAt,
      keepAliveMs: this.cfg.keepAliveMs,
      strips,
      bridge: {
        running: this.bridge.running,
        exits: this.bridgeExits,
        lastError: this.bridgeLastError,
        restartInMs: Math.max(0, this.bridgeRestartAt - now),
        idleDisconnectSeconds: this.cfg.idleDisconnectSeconds,
      },
      log: this.lines.slice(-40),
    }
  }
}

module.exports = { LedControl, DEFAULTS, PROTO_LABELS, hex }
