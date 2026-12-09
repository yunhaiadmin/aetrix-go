// 密码 UTF-8 字节长（账号安全批 1，量测 §11-4）：改密与找回共用口径。
// 运行：cd user_frontend && node tests/passwordBytes.test.mjs
import assert from 'node:assert/strict'
import { passwordByteLength } from '../src/utils/passwordBytes.ts'

let passed = 0
function checkEq(name, actual, expected) {
  assert.strictEqual(actual, expected, `${name}（实际 ${actual}）`)
  passed += 1
  console.log(`PASS ${name}`)
}

checkEq('空串 0 字节', passwordByteLength(''), 0)
checkEq('ASCII 每字 1 字节', passwordByteLength('abc123'), 6)
checkEq('中文每字 3 字节', passwordByteLength('密码'), 6)
checkEq('中英混合', passwordByteLength('a密码b'), 8)
checkEq('emoji 每字 4 字节', passwordByteLength('😀'), 4)
checkEq('8 字节下限边界', passwordByteLength('12345678'), 8)
checkEq('64 字节上限边界', passwordByteLength('a'.repeat(64)), 64)

console.log(`\n${passed} passed`)
