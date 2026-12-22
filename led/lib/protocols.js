/**
 * LED strip protocol drivers -- shared by the DSH plugin and kept byte-compatible
 * with the Android app in dev/ledctl.
 *
 * Two protocols, both confirmed on real hardware:
 *
 *   MR Star  ("GATT--DEMO")   BC <cmd> <len> payload 55
 *       0x01 power | 0x04 colour(hue+sat) | 0x05 brightness(0..1024)
 *       0x06 effect | 0x08 speed
 *       Colour is HUE + SATURATION, not RGB.
 *
 *   ELK      ("ELK-BLEDOM")   7E <op> <sub> p3..p7 EF   (fixed 9 bytes)
 *       0x07 0x05 0x03 R G B 0x10  -> colour (raw RGB)
 *       0x04 0x01 level mode FF FF 0x00 -> power/level
 *       0x04 0x04 on 00 on FF 0x00 -> dedicated switch
 *
 * Verified ELK frames (measured against an ELK-BLEDOM strip):
 *   7E 07 05 03 FF 00 00 10 EF -> red
 *   7E 07 05 03 00 FF 00 10 EF -> green
 *   7E 07 05 03 00 00 FF 10 EF -> blue
 *   7E 07 05 03 FF FF FF 10 EF -> steady white
 */

'use strict'

// ---------------------------------------------------------------- MR Star

const MR = {
  POWER: 0x01,
  LENGTH: 0x03,
  COLOR: 0x04,
  BRIGHTNESS: 0x05,
  EFFECT: 0x06,
  REVERSE: 0x07,
  SPEED: 0x08,
}

function mrFrame(cmd, payload) {
  return Buffer.from([0xbc, cmd, payload.length, ...payload, 0x55])
}

function be16(v) {
  const x = Math.max(0, Math.min(0xffff, Math.round(v)))
  return [(x >> 8) & 0xff, x & 0xff]
}

/** hue 0..360 degrees, sat 0..100 percent. */
function mrColourHs(hue, sat) {
  const h = ((Math.round(hue) % 360) + 360) % 360
  const s = Math.max(0, Math.min(100, sat))
  return mrFrame(MR.COLOR, [...be16(h), ...be16(Math.round(s * 10)), 0, 0])
}

function rgbToHs(rgb) {
  const r = ((rgb >> 16) & 0xff) / 255
  const g = ((rgb >> 8) & 0xff) / 255
  const b = (rgb & 0xff) / 255
  const max = Math.max(r, g, b)
  const min = Math.min(r, g, b)
  const d = max - min
  let h = 0
  if (d !== 0) {
    if (max === r) h = ((g - b) / d) % 6
    else if (max === g) h = (b - r) / d + 2
    else h = (r - g) / d + 4
    h *= 60
    if (h < 0) h += 360
  }
  const s = max === 0 ? 0 : d / max
  return [h, s * 100]
}

function mrColourRgb(rgb) {
  const [h, s] = rgbToHs(rgb)
  return mrColourHs(h, s)
}

function mrPower(on) {
  return mrFrame(MR.POWER, [on ? 1 : 0])
}

/** level 0..1 -> 0..1024 (1024, not 1000). */
function mrBrightness(level) {
  const v = Math.round(1024 * Math.max(0, Math.min(1, level)))
  return mrFrame(MR.BRIGHTNESS, [...be16(v), 0, 0, 0, 0])
}

function mrEffect(id) {
  return mrFrame(MR.EFFECT, be16(id))
}

function mrSpeed(pct) {
  return mrFrame(MR.SPEED, [Math.max(0, Math.min(100, Math.round(pct)))])
}

// -------------------------------------------------------------------- ELK

function elk(op, sub, p3, p4, p5, p6, p7) {
  return Buffer.from([0x7e, op & 0xff, sub & 0xff, p3 & 0xff, p4 & 0xff, p5 & 0xff, p6 & 0xff, p7 & 0xff, 0xef])
}

/** RGB at FULL scale; byte[7]=0x10 is the vendor's plain-colour flag. */
function elkColour(rgb) {
  return elk(0x07, 0x05, 0x03, (rgb >> 16) & 0xff, (rgb >> 8) & 0xff, rgb & 0xff, 0x10)
}

/** Level frame: byte[3] is the level, byte[4] the light mode. */
function elkLevel(level) {
  return elk(0x04, 0x01, Math.round(Math.max(0, Math.min(1, level)) * 255), 0xff, 0xff, 0xff, 0x00)
}

function elkSwitch(on) {
  return elk(0x04, 0x04, on ? 1 : 0, 0x00, on ? 1 : 0, 0xff, 0x00)
}

/** 速度 0..100 直接发 0x00..0x64（不是 0..255；duoCo 规范与社区实现一致）。 */
function elkSpeed(pct) {
  return elk(0x04, 0x02, Math.max(0, Math.min(100, Math.round(pct))), 0xff, 0xff, 0xff, 0x00)
}

/**
 * ELK built-in light patterns.
 *
 *   frame: 7E 05 03 (pattern + 128) 03 FF FF 00 EF
 *
 * Cross-checked against three independent sources, byte-identical to all of them:
 *   - the duoCo Strip APK, where BluetoothLEService.d(intent) builds
 *     {126, 5, 3, mode+128, 3, -1, -1, 0, -17}
 *   - user154lt/ELK-BLEDOM-Command-Util CommandUtils.createPatternCommand, which
 *     also documents the 29 pattern names below
 *   - 8none1/elk-bledob, which sniffed 7E 07 03 93 03 FF FF 00 EF off the air
 *     (0x93 = 147 = 19 + 128, i.e. pattern 19 = "Red Blue Cross Fade")
 *
 * The vendor app never wired its effect UI to this command, which is why it looked
 * unused while the protocol was first being reverse engineered.
 */
const ELK_PATTERNS = {
  纯红: 0, 纯蓝: 1, 纯绿: 2, 纯青: 3, 纯黄: 4, 纯紫: 5, 纯白: 6,
  三色跳变: 7, 七色跳变: 8,
  三色渐变: 9, 七色渐变: 10,
  红渐变: 11, 绿渐变: 12, 蓝渐变: 13, 黄渐变: 14,
  青渐变: 15, 紫渐变: 16, 白渐变: 17,
  红绿渐变: 18, 红蓝渐变: 19, 绿蓝渐变: 20,
  七色频闪: 21,
  红频闪: 22, 绿频闪: 23, 蓝频闪: 24, 黄频闪: 25,
  青频闪: 26, 紫频闪: 27, 白频闪: 28,
}

/** Canonical English names, index == pattern number. */
const ELK_PATTERN_NAMES = [
  'Static Red', 'Static Blue', 'Static Green', 'Static Cyan', 'Static Yellow',
  'Static Purple', 'Static White',
  'Three Color Jumping Change', 'Seven Color Jumping Change',
  'Three Color Cross Fade', 'Seven Color Cross Fade',
  'Red Gradual Change', 'Green Gradual Change', 'Blue Gradual Change',
  'Yellow Gradual Change', 'Cyan Gradual Change', 'Purple Gradual Change',
  'White Gradual Change',
  'Red Green Cross Fade', 'Red Blue Cross Fade', 'Green Blue Cross Fade',
  'Seven color Strobe Flash',
  'Red Strobe Flash', 'Green Strobe Flash', 'Blue Strobe Flash',
  'Yellow Strobe Flash', 'Cyan Strobe Flash', 'Purple Strobe Flash',
  'White Strobe Flash',
]

/** pattern 0..28, clamped exactly like the reference implementation. */
function elkPattern(pattern) {
  const p = Math.max(0, Math.min(28, Math.round(Number(pattern) || 0)))
  return elk(0x05, 0x03, p + 128, 0x03, 0xff, 0xff, 0x00)
}

// ------------------------------------------- per-protocol effect lists
//
// The two families number effects in unrelated spaces and do not overlap in
// meaning, so each strip gets ITS OWN list rather than a merged "semantic"
// catalogue. An effect is always a deliberate, per-strip choice, and a choice
// should be made from the ids the chosen strip actually understands.
//
// [id, library name, 中文]
const MR_EFFECT_SPEC = [
  // 基础
  [1, 'AUTOMATIC_LOOP', '自动循环'],
  [2, 'SYMPHONY', '声控律动'],
  [3, 'COLORFUL_ENERGY', '多彩能量'],
  [4, 'COLORFUL_JUMPS', '多彩跳变'],
  [7, 'RAINBOW_STROBE', '七色频闪'],
  [10, 'RAINBOW_GRADIENT', '七色渐变'],
  [26, 'COLORFUL_FLUTTERING', '多彩飘动'],
  [27, 'RGB_FLUTTERING', '红绿蓝飘动'],
  [28, 'YCP_FLUTTERING', '黄青紫飘动'],
  [29, 'COLORFUL_BRUSHING', '多彩扫过'],
  [30, 'RGB_COLOR_BRUSHING', '红绿蓝扫过'],
  [31, 'YCP_COLOR_BRUSHING', '黄青紫扫过'],
  [32, 'COLOR_BRUSH_CLOSED_PULL', '彩色收拢'],
  // 开合
  [35, 'RAINBOW_OPEN_CLOSE', '七色开合'],
  [36, 'RGB_OPEN_CLOSE', '红绿蓝开合'],
  [37, 'YCP_OPEN_CLOSE', '黄青紫开合'],
  [38, 'RED_OPEN_CLOSE', '红开合'],
  [39, 'GREEN_OPEN_CLOSE', '绿开合'],
  [40, 'BLUE_OPEN_CLOSE', '蓝开合'],
  [41, 'YELLOW_OPEN_CLOSE', '黄开合'],
  [42, 'CYAN_OPEN_CLOSE', '青开合'],
  [43, 'PURPLE_OPEN_CLOSE', '紫开合'],
  [44, 'WHITE_OPEN_CLOSE', '白开合'],
  // 明暗渐变
  [45, 'RAINBOW_LIGHT_DARK_TRANSITION', '七色明暗渐变'],
  [46, 'RGB_LIGHT_DARK_TRANSITION', '红绿蓝明暗渐变'],
  [47, 'VGY_LIGHT_DARK_TRANSITION', '紫绿黄明暗渐变'],
  [48, 'RED_LIGHT_DARK_TRANSITION', '红明暗渐变'],
  [49, 'GREEN_LIGHT_DARK_TRANSITION', '绿明暗渐变'],
  [50, 'BLUE_LIGHT_DARK_TRANSITION', '蓝明暗渐变'],
  [51, 'CYAN_LIGHT_DARK_TRANSITION', '青明暗渐变'],
  [52, 'YELLOW_LIGHT_DARK_TRANSITION', '黄明暗渐变'],
  [53, 'PURPLE_LIGHT_DARK_TRANSITION', '紫明暗渐变'],
  [54, 'WHITE_LIGHT_DARK_TRANSITION', '白明暗渐变'],
  // 流水
  [55, 'RAINBOW_FLOWING_WATER', '七色流水'],
  [56, 'RGB_RUNNING_WATER', '红绿蓝流水'],
  [57, 'VY_RUNNING_WATER', '紫黄流水'],
  [58, 'RG_RUNNING_WATER', '红绿流水'],
  [59, 'GB_RUNNING_WATER', '绿蓝流水'],
  [60, 'YB_RUNNING_WATER', '黄蓝流水'],
  [61, 'YC_RUNNING_WATER', '黄青流水'],
  [62, 'GP_RUNNING_WATER', '绿紫流水'],
  // 拖尾
  [76, 'RAINBOW_TRAILING', '七色拖尾'],
  [77, 'RED_TRAILING', '红拖尾'],
  [78, 'GREEN_TRAILING', '绿拖尾'],
  [79, 'BLUE_TRAILING', '蓝拖尾'],
  [80, 'YELLOW_TRAILING', '黄拖尾'],
  [81, 'CYAN_TRAILING', '青拖尾'],
  [82, 'PURPLE_TRAILING', '紫拖尾'],
  [83, 'WHITE_TRAILING', '白拖尾'],
  // 追逐
  [9, 'YPB_STROBE', '黄紫蓝频闪'],
  [84, 'RED_RUNNING', '红追逐'],
  [85, 'GREEN_RUNNING', '绿追逐'],
  [86, 'BLUE_RUNNING', '蓝追逐'],
  [87, 'YELLOW_RUNNING', '黄追逐'],
  [88, 'CYAN_RUNNING', '青追逐'],
  [89, 'PURPLE_RUNNING', '紫追逐'],
  [90, 'WHITE_RUNNING', '白追逐'],
  [91, 'RAINBOW_RUNNING', '七色追逐'],
  [92, 'BGR_RUNNING', '蓝绿红追逐'],
  [93, 'PCY_RUNNING', '紫青黄追逐'],
  [94, 'BPCY_RUNNING', '蓝紫青黄追逐'],
  [95, 'BGCY_RUNNING', '蓝绿青黄追逐'],
]

/** ELK's pattern table, paired with its canonical English names. */
const ELK_EFFECT_SPEC = ELK_PATTERN_NAMES.map((english, id) => {
  const cn = Object.keys(ELK_PATTERNS).find((k) => ELK_PATTERNS[k] === id) || english
  return [id, english, cn]
})

function toEffectList(spec) {
  return spec.map(([id, name, cn]) => ({
    id,
    name,
    cn,
    label: `${cn}（${id}）`,
  }))
}

const MR_EFFECT_LIST = toEffectList(MR_EFFECT_SPEC)
const ELK_EFFECT_LIST = toEffectList(ELK_EFFECT_SPEC)

/**
 * The effect list for one protocol, i.e. what that strip can actually be told to do.
 *
 * MR Star understands about 62 named effects (mr_star_ble 0.3.2's Effect enum); ELK
 * understands its 29 built-in patterns. Ids 5/6/33/34/63 exist in the enum only as
 * comments, so they are not offered.
 */
function effectsFor(proto) {
  return proto === PROTO.ELK ? ELK_EFFECT_LIST : MR_EFFECT_LIST
}

/**
 * Resolve a per-protocol effect choice to a native id.
 *
 * Accepts a raw id, a 中文 label, or the library name -- but only within the given
 * protocol's own list, because the two lists share no numbering. `null`/`undefined`
 * means "no effect", which is the normal case: the status indication is pure colour.
 */
function resolveNativeEffect(value, proto) {
  if (value == null || value === '') return null
  if (typeof value === 'number') return clampEffectId(proto, value)
  const text = String(value).trim()
  if (/^\d+$/.test(text)) return clampEffectId(proto, Number(text))
  const list = effectsFor(proto)
  const hit = list.find((e) => e.cn === text)
    || list.find((e) => e.name.toLowerCase() === text.toLowerCase())
    || list.find((e) => e.label === text)
  return hit ? hit.id : null
}

// ------------------------------------------------- unified effect catalogue

/**
 * ONE semantic name -> the id each protocol must be told.
 *
 * This is the piece that keeps two different protocols looking the same. The two
 * families number effects in unrelated spaces, so a name is the only stable key:
 *
 *   name            ELK (pattern 0..28)        MR Star (library effect id)
 *   --------------  -------------------------  -----------------------------
 *   三色跳变          7                          4   COLORFUL_JUMPS
 *   七色渐变         10                         10   RAINBOW_GRADIENT
 *   白渐变           17                         54   WHITE_LIGHT_DARK_TRANSITION
 *   七色频闪         21                          7   RAINBOW_STROBE
 *   彩虹流水         (none)                     55   RAINBOW_FLOWING_WATER
 *
 * `null` means that protocol has no visually equivalent effect; the driver then
 * leaves that strip on its last colour instead of showing something misleading.
 *
 * The ELK ids come from PatternData.kt; the MR Star ids from the Effect enum in
 * mr_star_ble 0.3.2. Pairs are only listed where the two tables describe the same
 * thing (both list "seven colour jumping change", "cross fade", "strobe flash",
 * and so on in the same order).
 */
const EFFECT_CATALOGUE = [
  // name           elk   mrstar
  ['纯红',            0,   null],
  ['纯蓝',            1,   null],
  ['纯绿',            2,   null],
  ['纯青',            3,   null],
  ['纯黄',            4,   null],
  ['纯紫',            5,   null],
  ['纯白',            6,   null],
  ['三色跳变',         7,   4],    // COLORFUL_JUMPS
  ['七色跳变',         8,   4],
  ['三色渐变',         9,   10],   // RAINBOW_GRADIENT
  ['七色渐变',        10,   10],
  // ELK's "gradual change" family pairs with MR Star's colour light/dark
  // transitions, which is the closest thing it has to one-colour gradual cycling
  ['红渐变',          11,   48],   // RED_LIGHT_DARK_TRANSITION
  ['绿渐变',          12,   49],   // GREEN_LIGHT_DARK_TRANSITION
  ['蓝渐变',          13,   50],   // BLUE_LIGHT_DARK_TRANSITION
  ['黄渐变',          14,   null], // MR Star has no yellow transition
  ['青渐变',          15,   51],   // CYAN_LIGHT_DARK_TRANSITION
  ['紫渐变',          16,   53],   // PURPLE_LIGHT_DARK_TRANSITION
  ['白渐变',          17,   54],   // WHITE_LIGHT_DARK_TRANSITION
  // ELK's cross fades pair with MR Star's running-water two-colour families
  ['红绿渐变',        18,   58],   // RG_RUNNING_WATER
  ['红蓝渐变',        19,   56],   // RGB_RUNNING_WATER (red/blue leading pair)
  ['绿蓝渐变',        20,   59],   // GB_RUNNING_WATER
  // ELK's "strobe flash" pairs with MR Star's trailing family for that colour
  ['七色频闪',        21,    7],   // RAINBOW_STROBE
  ['红频闪',          22,   77],   // RED_TRAILING
  ['绿频闪',          23,   78],   // GREEN_TRAILING
  ['蓝频闪',          24,   79],   // BLUE_TRAILING
  ['黄频闪',          25,   80],   // YELLOW_TRAILING
  ['青频闪',          26,   81],   // CYAN_TRAILING
  ['紫频闪',          27,   82],   // PURPLE_TRAILING
  ['白频闪',          28,   83],   // WHITE_TRAILING
  // MR Star effects with no ELK equivalent
  ['彩虹流水',        null, 55],   // RAINBOW_FLOWING_WATER
  ['彩虹拖尾',        null, 76],   // RAINBOW_TRAILING
  ['白色追逐',        null, 90],   // WHITE_RUNNING
  ['彩虹追逐',        null, 91],   // RAINBOW_RUNNING
  ['声控律动',        null,  2],   // SYMPHONY
  ['自动循环',        null,  1],   // AUTOMATIC_LOOP
]

/** name -> { elk, mrstar }, plus the ordered name list for UI use. */
const EFFECT_BY_NAME = new Map()
for (const [n, elk, mrstar] of EFFECT_CATALOGUE) {
  EFFECT_BY_NAME.set(n, { name: n, elk, mrstar })
}

/**
 * Resolve a semantic effect name (or a raw per-protocol id) to this protocol's id.
 *
 *   resolveEffect('七色渐变', PROTO.ELK)      -> 10
 *   resolveEffect('七色渐变', PROTO.MR)       -> 10
 *   resolveEffect('彩虹流水', PROTO.ELK)      -> null   (no ELK equivalent)
 *   resolveEffect('七色渐变', PROTO.MR, 55)   -> 55     (explicit override)
 *
 * @param {string|number|null} name  catalogue name, or a raw id
 * @param {string} proto             PROTO.ELK or PROTO.MR
 * @param {number} [override]        an explicit per-protocol id that wins
 */
function resolveEffect(name, proto, override) {
  if (override != null && Number.isFinite(Number(override))) {
    return clampEffectId(proto, Number(override))
  }
  if (name == null) return null
  if (typeof name === 'number') return clampEffectId(proto, name)

  const entry = EFFECT_BY_NAME.get(String(name))
  if (entry) {
    const v = proto === PROTO.ELK ? entry.elk : entry.mrstar
    return v == null ? null : v
  }
  // fall back to the protocol's own legacy name table
  const table = proto === PROTO.ELK ? ELK_PATTERNS : MR_EFFECTS
  return table[name] ?? null
}

function clampEffectId(proto, v) {
  const limit = proto === PROTO.ELK ? 28 : 95
  return Math.max(0, Math.min(limit, Math.round(v)))
}

// ------------------------------------------------------- protocol dispatch

const PROTO = { MR: 'mrstar', ELK: 'elk' }

/**
 * Render one abstract effect into the ordered frame list for a given protocol.
 *
 * effect: {
 *   rgb    0xRRGGBB
 *   level  0..1
 *   speed  0..100 or null/undefined to leave the strip's own speed alone
 *   effect protocol-native effect id or null
 *          MR Star: 0..~95 (BC 06 02)
 *          ELK:     0..28  (7E 05 03, pattern+128)
 *   on     boolean
 * }
 *
 * The speed frame is only emitted when a speed is asked for: it is an extra GATT
 * write, and a status light that never sets speed should not pay for one on every
 * keepalive.
 */
function render(proto, effect) {
  if (!effect.on) {
    return [proto === PROTO.ELK ? elkSwitch(false) : mrPower(false)]
  }
  const withSpeed = (frames) => {
    if (effect.speed != null) {
      frames.push(proto === PROTO.ELK ? elkSpeed(effect.speed) : mrSpeed(effect.speed))
    }
    return frames
  }
  if (proto === PROTO.ELK) {
    // Brightness rides the power frame's byte[3] and colour gets its own frame, so
    // neither disturbs the other. A pattern, when asked for, comes last so it wins.
    const frames = [elkSwitch(true), elkLevel(effect.level), elkColour(effect.rgb)]
    if (effect.effect != null) frames.push(elkPattern(effect.effect))
    return withSpeed(frames)
  }
  // MR Star needs its own brightness command; colour is hue+saturation only.
  const frames = [mrPower(true), mrBrightness(effect.level), mrColourRgb(effect.rgb)]
  if (effect.effect != null) frames.push(mrEffect(effect.effect))
  return withSpeed(frames)
}

/**
 * 保活帧：灯带已经在线、目标状态没变时，只重发"当前外观"的那一帧。
 *
 * 不再重发开灯/亮度帧：有的 MR 灯带收到开灯帧会先回到默认颜色，再等颜色帧到达
 * 才变回来，于是每次保活都闪一下别的颜色。单帧写入同样能刷新蓝牙桥的空闲计时、
 * 也能纠正偶发丢帧，只是不碰开关和亮度。
 */
function renderKeepAlive(proto, effect) {
  if (!effect.on) {
    return [proto === PROTO.ELK ? elkSwitch(false) : mrPower(false)]
  }
  if (proto === PROTO.ELK) {
    return [effect.effect != null ? elkPattern(effect.effect) : elkColour(effect.rgb)]
  }
  return [effect.effect != null ? mrEffect(effect.effect) : mrColourRgb(effect.rgb)]
}

module.exports = {
  PROTO,
  MR,
  mrFrame,
  mrColourHs,
  mrColourRgb,
  mrPower,
  mrBrightness,
  mrEffect,
  mrSpeed,
  rgbToHs,
  elk,
  elkColour,
  elkLevel,
  elkSwitch,
  elkSpeed,
  elkPattern,
  ELK_PATTERNS,
  ELK_PATTERN_NAMES,
  // Per-protocol effect lists: the two families do not share a numbering, so each
  // strip is offered its own ids. This is what the UI lists.
  MR_EFFECT_LIST,
  ELK_EFFECT_LIST,
  effectsFor,
  resolveNativeEffect,
  // Reference only. This is the cross-protocol mapping table reverse-engineered from
  // the two apps; it is kept as documentation (see effects-table.js) but is no longer
  // how an effect is chosen -- the status indication is pure colour, and a per-strip
  // effect is a native id from that strip's own list.
  EFFECT_CATALOGUE,
  EFFECT_BY_NAME,
  resolveEffect,
  render,
  renderKeepAlive,
}
