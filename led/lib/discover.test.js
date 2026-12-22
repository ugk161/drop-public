'use strict'

// 运行：node --test led/lib/
const test = require('node:test')
const assert = require('node:assert')
const { matchStrips } = require('./discover')

const MR_MATCH = 'GATT--DEMO'
const ELK_MATCH = 'ELK-BLEDOM'

test('旧地址还在广播：两条同名 MR 灯带保持不变', () => {
  const strips = [
    { index: 1, name: '灯带 1', address: 'AA:00:00:00:00:01', proto: 'mrstar', match: MR_MATCH },
    { index: 2, name: '灯带 2', address: 'AA:00:00:00:00:02', proto: 'mrstar', match: MR_MATCH },
  ]
  const devices = [
    { address: 'aa:00:00:00:00:02', name: MR_MATCH, rssi: -50 },
    { address: 'AA:00:00:00:00:01', name: MR_MATCH, rssi: -70 },
  ]
  const res = matchStrips(strips, devices)
  assert.equal(res.changes.length, 0)
  assert.equal(res.bindings.find((b) => b.index === 1).address, 'AA:00:00:00:00:01')
  assert.equal(res.bindings.find((b) => b.index === 2).address, 'AA:00:00:00:00:02')
})

test('ELK 换地址：按广播名重新绑定，旧地址不再被占用', () => {
  const strips = [
    { index: 1, name: '灯带 1', address: 'AA:00:00:00:00:01', proto: 'mrstar', match: MR_MATCH },
    { index: 2, name: '灯带 2', address: 'AA:00:00:00:00:02', proto: 'mrstar', match: MR_MATCH },
    { index: 3, name: '灯带 3', address: 'BE:96:93:00:11:33', proto: 'elk', match: ELK_MATCH },
  ]
  const devices = [
    { address: 'AA:00:00:00:00:01', name: MR_MATCH, rssi: -60 },
    { address: 'AA:00:00:00:00:02', name: MR_MATCH, rssi: -55 },
    { address: 'C1:22:33:44:55:66', name: 'ELK-BLEDOM', rssi: -40 },
  ]
  const res = matchStrips(strips, devices)
  assert.equal(res.changes.length, 1)
  assert.deepEqual(res.changes[0], {
    index: 3, name: '灯带 3', from: 'BE:96:93:00:11:33', to: 'C1:22:33:44:55:66',
  })
  assert.equal(res.unmatched.length, 0)
})

test('没有候选时进 unmatched，不会乱绑到别的设备', () => {
  const strips = [
    { index: 1, name: '灯带 1', address: 'AA:00:00:00:00:01', proto: 'mrstar', match: MR_MATCH },
    { index: 2, name: '灯带 2', address: 'AA:00:00:00:00:02', proto: 'mrstar', match: MR_MATCH },
  ]
  const devices = [{ address: 'BB:00:00:00:00:09', name: MR_MATCH, rssi: -50 }]
  const res = matchStrips(strips, devices)
  assert.equal(res.bindings.length, 1)
  assert.equal(res.bindings[0].address, 'BB:00:00:00:00:09')
  assert.equal(res.unmatched.length, 1)
  assert.equal(res.unmatched[0].index, 2)
})
