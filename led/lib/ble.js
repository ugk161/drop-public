/**
 * Talks to ble_bridge.ps1: spawns it once and multiplexes JSON lines over stdio.
 *
 * Why a PowerShell child instead of a native npm BLE module: the bridge uses the
 * Windows WinRT Bluetooth stack directly, so there is nothing to compile, no
 * node-gyp, and no Nordic dongle. It also means the plugin works on a machine that
 * merely has Bluetooth, which is the common case for the DSH desktop app.
 *
 * REQUEST CORRELATION -- the bug this file was rewritten to survive.
 *
 * The first version matched replies to requests by ORDER: every reply was handed to
 * `pending.shift()`. That is only correct while every request gets exactly one
 * reply. A request that times out is removed from the queue, and then the late
 * reply for it is handed to the NEXT request -- and from that moment on every
 * caller has someone else's answer. In practice a single slow connect (which is
 * normal: the bridge retries service discovery up to 5 times) permanently desynced
 * the channel, so the plugin reported success for frames that never went out and
 * the strips silently stopped following the agent.
 *
 * Requests now carry an `id` that ble_bridge.ps1 echoes back, replies are matched
 * through a Map, and a reply whose id is unknown is dropped rather than
 * mis-delivered. Combined with `onEvent`, which surfaces anything the bridge pushes
 * on its own (idle-disconnects), the channel cannot be knocked out of step.
 */

'use strict'

const { spawn } = require('node:child_process')
const path = require('node:path')
const fs = require('node:fs')

const DEFAULT_TIMEOUT_MS = 15000

class BleBridge {
  /**
   * @param {object} opts
   * @param {string} [opts.script]  path to ble_bridge.ps1
   * @param {(msg:string)=>void} [opts.log]
   * @param {(evt:object)=>void} [opts.onEvent]  bridge-pushed notifications
   * @param {number} [opts.idleDisconnectSeconds]  forwarded as DSH_LED_IDLE_DISCONNECT_S
   */
  constructor(opts = {}) {
    this.script = opts.script || path.join(__dirname, '..', 'ble_bridge.ps1')
    this.log = opts.log || (() => {})
    this.onEvent = opts.onEvent || (() => {})
    this.idleDisconnectSeconds = opts.idleDisconnectSeconds
    this.proc = null
    /** @type {Map<number, {resolve:Function, reject:Function}>} */
    this.pending = new Map()
    this.buf = ''
    this.starting = null
    this.seq = 0
    this.exits = 0
    /** @type {Set<(code:number|null)=>void>} */
    this.exitListeners = new Set()
  }

  get running() {
    return this.proc !== null
  }

  _findPowerShell() {
    // Prefer Windows PowerShell: WinRT projection works there, and pwsh may not
    // exist on a stock Windows install.
    const candidates = [
      process.env.DSH_LED_POWERSHELL,
      'C:\\Windows\\System32\\WindowsPowerShell\\v1.0\\powershell.exe',
      'powershell.exe',
      'pwsh.exe',
    ].filter(Boolean)
    for (const c of candidates) {
      if (c.includes('\\') && !fs.existsSync(c)) continue
      return c
    }
    return 'powershell.exe'
  }

  /** Subscribe to bridge-process death, so a supervisor can respawn it. */
  onExit(fn) {
    this.exitListeners.add(fn)
    return () => this.exitListeners.delete(fn)
  }

  async start() {
    if (this.proc) return
    if (this.starting) return this.starting
    if (!fs.existsSync(this.script)) {
      throw new Error(`ble_bridge.ps1 not found at ${this.script}`)
    }
    const exe = this._findPowerShell()
    this.starting = new Promise((resolve, reject) => {
      const env = { ...process.env }
      if (this.idleDisconnectSeconds != null) {
        env.DSH_LED_IDLE_DISCONNECT_S = String(this.idleDisconnectSeconds)
      }
      const proc = spawn(
        exe,
        ['-NoProfile', '-NonInteractive', '-ExecutionPolicy', 'Bypass', '-File', this.script],
        { stdio: ['pipe', 'pipe', 'pipe'], windowsHide: true, env },
      )
      let settled = false
      const fail = (err) => {
        if (settled) return
        settled = true
        this.starting = null
        reject(err)
      }
      proc.on('error', fail)
      proc.stdout.setEncoding('utf8')
      proc.stdout.on('data', (chunk) => this._onData(chunk))
      proc.stderr.setEncoding('utf8')
      proc.stderr.on('data', (chunk) => this.log(`[ble] ${String(chunk).trim()}`))
      proc.on('exit', (code) => {
        this.proc = null
        this.starting = null
        this.exits += 1
        const err = new Error(`ble_bridge exited (code ${code})`)
        for (const [, waiter] of this.pending) waiter.reject(err)
        this.pending.clear()
        fail(err)
        for (const fn of this.exitListeners) {
          try { fn(code) } catch { /* a listener must not break the exit path */ }
        }
      })
      this.proc = proc
      // wait for the bridge to answer a ping, proving WinRT types loaded
      this._send({ cmd: 'ping' })
        .then(() => {
          if (!settled) { settled = true; resolve() }
        })
        .catch(fail)
    })
    return this.starting
  }

  _onData(chunk) {
    this.buf += chunk
    let idx
    while ((idx = this.buf.indexOf('\n')) >= 0) {
      const line = this.buf.slice(0, idx).trim()
      this.buf = this.buf.slice(idx + 1)
      if (!line) continue
      let msg
      try {
        msg = JSON.parse(line)
      } catch {
        this.log(`[ble] unparseable reply: ${line.slice(0, 200)}`)
        continue
      }
      // A reply without a known id is a bridge-pushed event (idle-disconnect), or a
      // late reply whose waiter already timed out. Both are handled the same way:
      // out of band, never handed to an unrelated caller.
      const waiter = msg && msg.id != null ? this.pending.get(msg.id) : undefined
      if (!waiter) {
        if (msg && msg.event) this.onEvent(msg)
        else this.log(`[ble] orphan reply: ${line.slice(0, 200)}`)
        continue
      }
      this.pending.delete(msg.id)
      waiter.resolve(msg)
    }
  }

  _send(req, timeoutMs = DEFAULT_TIMEOUT_MS) {
    return new Promise((resolve, reject) => {
      if (!this.proc) return reject(new Error('bridge not running'))
      const id = ++this.seq
      const timer = setTimeout(() => {
        if (this.pending.delete(id)) {
          reject(new Error(`bridge timeout after ${timeoutMs}ms for ${req.cmd}`))
        }
      }, timeoutMs)
      this.pending.set(id, {
        resolve: (v) => { clearTimeout(timer); resolve(v) },
        reject: (e) => { clearTimeout(timer); reject(e) },
      })
      try {
        this.proc.stdin.write(`${JSON.stringify({ ...req, id })}\n`)
      } catch (e) {
        if (this.pending.delete(id)) { clearTimeout(timer); reject(e) }
      }
    })
  }

  async request(req, timeoutMs) {
    await this.start()
    return this._send(req, timeoutMs)
  }

  /** Devices Windows already knows about (the strips stop advertising once connected). */
  async cached() {
    const r = await this.request({ cmd: 'cached' })
    return r.devices || []
  }

  /** Bridge-side view: which handles are actually cached, and how old they are. */
  async status() {
    return this.request({ cmd: 'status' })
  }

  async connect(address) {
    return this.request({ cmd: 'connect', address })
  }

  /**
   * Drop cached GATT handles so the next write rediscovers services.
   *
   * Disposing the handle is what makes Windows release the link; merely forgetting
   * it locally leaves the old connection in place, which is how the next discovery
   * fails with "characteristic FFF3 not present".
   */
  async forget(addresses) {
    const list = Array.isArray(addresses) ? addresses : [addresses]
    return this.request({ cmd: 'forget', addresses: list })
  }

  /** Send one frame to one strip. */
  async send(address, frame) {
    return this.request({ cmd: 'send', address, hex: frame.toString('hex') })
  }

  /**
   * Send one frame to several strips. Each strip gets its own write; a failure on
   * one never blocks the others, which matters because a status light should keep
   * working while a second strip is asleep.
   */
  async sendAll(addresses, frame) {
    return this.request({
      cmd: 'sendAll',
      hex: frame.toString('hex'),
      addresses,
    })
  }

  async stop() {
    if (!this.proc) return
    try { await this._send({ cmd: 'quit' }, 3000) } catch { /* ignore */ }
    try { this.proc.kill() } catch { /* ignore */ }
    this.proc = null
  }
}

module.exports = { BleBridge }
