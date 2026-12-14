// One synthetic SDK invocation per process. Never read a DSH profile or run tools.
import assert from 'node:assert/strict'
import {createHash} from 'node:crypto'
import {readFileSync} from 'node:fs'
import path from 'node:path'
import {pathToFileURL} from 'node:url'

const dist = path.resolve(process.env.DSH_INSTALL_DIR, '../../@earendil-works/pi-ai/dist')
function sdk(name, expected) {
  const file = path.join(dist, name)
  assert.equal(createHash('sha256').update(readFileSync(file)).digest('hex'), expected)
  return import(pathToFileURL(file))
}
const {normalizeContext} = await sdk('utils/transcript.js', 'f01f0d0350ad47b6b91ce5ff788a3321deb40f3a7ac657cce360a91e1590f74d')
const {mode, port, token, messages} = JSON.parse(readFileSync(0, 'utf8'))
assert(Number.isInteger(port) && port > 1024 && port <= 65535 && port !== 8317)
assert(['opt-in', 'default', 'agent'].includes(mode))
const chat = mode === 'opt-in'
const {stream} = chat
  ? await sdk('api/openai-completions.js', 'd97595cbf75b86bce52b2c11d345b0440b0b09c0a103d78e85c1ab107c3f3759')
  : await sdk('api/openai-responses.js', '14abe6fe44bc6b40268c44c6d7372ae46bb23662db95be8b28d3d0cb905636dd')
const model = {id:'doubao-auto', name:'doubao-auto', provider:'cpa', baseUrl:`http://127.0.0.1:${port}/v1`,
  api:chat ? 'openai-completions' : 'openai-responses', input:['text'], reasoning:true,
  ...(chat ? {compat:{supportsStore:false}} : {}), contextWindow:256000, maxTokens:4096,
  cost:{input:0,output:0,cacheRead:0,cacheWrite:0}}
const ctx = {messages}
if (mode === 'agent') {
  ctx.systemPrompt = 'LAB_DEVELOPER'
  ctx.tools = [{name:'fixture_only', description:'Synthetic schema', parameters:{type:'object', properties:{}}}]
}
let requests = 0, status
const sessionId = 'synthetic-session'
const options = {apiKey:token, sessionId, maxRetries:0, reasoningEffort:'low', headers:{'X-Session-Id':sessionId},
  fetch:async(url, init) => {
    assert.equal(String(url), model.baseUrl + (chat ? '/chat/completions' : '/responses'))
    assert.equal(++requests, 1)
    const p = JSON.parse(init.body)
    assert.equal(p.stream, true)
    if (chat) {
      assert.equal(p.store, messages.length === 1 ? true : undefined)
      assert.equal(p.reasoning_effort, 'low')
    } else {
      assert.equal(p.store, false)
      if (mode === 'agent') {
        assert.equal(p.input[0].role, 'developer')
        assert.equal(p.tools.length, 1)
      }
    }
    const response = await fetch(url, {...init, redirect:'error'})
    status = response.status
    return response
  }}
if (chat) options.onPayload = p => {
  assert(!ctx.tools && !ctx.systemPrompt && !p.tools && !p.instructions)
  assert.equal(p.store, undefined)
  assert.equal(p.messages.length, messages.length)
  assert(p.messages.every((m,i) => m.role === (i % 2 ? 'assistant' : 'user')))
  return p.messages.length === 1 ? {...p,store:true} : p
}
const answer = await stream(model, normalizeContext(ctx), options).result()
assert.equal(requests, 1)
assert.equal(status, chat ? 200 : 400)
assert.equal(answer.stopReason, chat ? 'stop' : 'error')
if (chat) assert.equal(answer.content.map(c=>c.text).join(''), 'SYNTHETIC_OK')
process.stdout.write(JSON.stringify({status, answer:chat ? answer : undefined}))
