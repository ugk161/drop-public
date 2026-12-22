'use strict'

// 运行：node --test led/lib/
const test = require('node:test')
const assert = require('node:assert')
const {
  PROTO, mrSpeed, elkSpeed, elkPattern, elkColour, elkLevel, elkSwitch, mrBrightness, render, renderKeepAlive,
} = require('./protocols')

const hex = (buf) => buf.toString('hex').toUpperCase()

test('MR 速度帧：BC 08 01 <0..100> 55', () => {
  assert.equal(hex(mrSpeed(50)), 'BC08013255')
  assert.equal(hex(mrSpeed(0)), 'BC08010055')
  assert.equal(hex(mrSpeed(150)), 'BC08016455') // 超过 100 截到 100
})

test('ELK 速度帧：0..100 直接发，不是 0..255', () => {
  assert.equal(hex(elkSpeed(100)), '7E040264FFFFFF00EF')
  assert.equal(hex(elkSpeed(50)), '7E040232FFFFFF00EF')
  assert.equal(hex(elkSpeed(0)), '7E040200FFFFFF00EF')
})

test('ELK 灯效帧：7E 05 03 <pattern+128> 03 FF FF 00 EF', () => {
  assert.equal(hex(elkPattern(21)), '7E05039503FFFF00EF')
  assert.equal(hex(elkPattern(0)), '7E05038003FFFF00EF')
  assert.equal(hex(elkPattern(99)), '7E05039C03FFFF00EF') // 截到 28
})

test('ELK 颜色/亮度/开关帧', () => {
  assert.equal(hex(elkColour(0xff0000)), '7E070503FF000010EF')
  assert.equal(hex(elkLevel(1)), '7E0401FFFFFFFF00EF')
  assert.equal(hex(elkSwitch(false)), '7E0404000000FF00EF')
  assert.equal(hex(elkSwitch(true)), '7E0404010001FF00EF')
})

test('MR 亮度：0..1 映射到 0..1024', () => {
  assert.equal(hex(mrBrightness(0)), 'BC050600000000000055')
  assert.equal(hex(mrBrightness(1)), 'BC050604000000000055')
})

test('render：关灯只发关灯帧；带 speed 时才追加速度帧', () => {
  const off = render(PROTO.ELK, { on: false, rgb: 0, level: 0, speed: 50, effect: null })
  assert.equal(off.length, 1)
  assert.equal(hex(off[0]), '7E0404000000FF00EF')

  const noSpeed = render(PROTO.MR, { on: true, rgb: 0x0000ff, level: 1, speed: null, effect: null })
  assert.ok(noSpeed.every((f) => f[1] !== 0x08), '没给 speed 不该发速度帧')

  const withSpeed = render(PROTO.MR, { on: true, rgb: 0x0000ff, level: 1, speed: 50, effect: null })
  assert.equal(hex(withSpeed[withSpeed.length - 1]), 'BC08013255')

  const withEffect = render(PROTO.ELK, { on: true, rgb: 0xffffff, level: 1, speed: null, effect: 21 })
  assert.equal(hex(withEffect[withEffect.length - 1]), '7E05039503FFFF00EF')
})

test('renderKeepAlive：只发当前外观一帧，不带开关/亮度帧', () => {
  // MR 纯色：只发颜色帧（不发 BC 01 开灯帧，免得灯带先闪默认色）
  const mr = renderKeepAlive(PROTO.MR, { on: true, rgb: 0xff0000, level: 0.08, speed: 50, effect: null })
  assert.equal(mr.length, 1)
  assert.equal(hex(mr[0]), 'BC0406000003E8000055')

  // MR 灯效：只发灯效帧
  const mrEffect = renderKeepAlive(PROTO.MR, { on: true, rgb: 0xff0000, level: 0.08, speed: null, effect: 10 })
  assert.equal(mrEffect.length, 1)
  assert.equal(hex(mrEffect[0]), 'BC0602000A55')

  // ELK 纯色：只发颜色帧；灯效：只发灯效帧
  const elk = renderKeepAlive(PROTO.ELK, { on: true, rgb: 0x00ff00, level: 1, speed: null, effect: null })
  assert.equal(elk.length, 1)
  assert.equal(hex(elk[0]), '7E07050300FF0010EF')
  const elkEffect = renderKeepAlive(PROTO.ELK, { on: true, rgb: 0x00ff00, level: 1, speed: null, effect: 21 })
  assert.equal(elkEffect.length, 1)
  assert.equal(hex(elkEffect[0]), '7E05039503FFFF00EF')

  // 关灯状态：保活继续发关灯帧
  const off = renderKeepAlive(PROTO.MR, { on: false, rgb: 0, level: 0, speed: null, effect: null })
  assert.equal(off.length, 1)
  assert.equal(hex(off[0]), 'BC01010055')
})
