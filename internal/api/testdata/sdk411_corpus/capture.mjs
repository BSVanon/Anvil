// Records real @bsv/sdk 4.1.1 AuthFetch requests for the payment binding
// corpus. Run through TestRecordSDK411Corpus (sdk411_corpus_record_test.go),
// which starts the loopback recorder and passes:
//   node capture.mjs <recorder origin> <inputs.json> <corpus.json> <sdk dir>
// The wallet is a stub: test keys, an unfunded payment, no broadcaster.
import { createRequire } from 'node:module'
import { randomBytes } from 'node:crypto'
import { readFileSync, writeFileSync } from 'node:fs'
import { resolve } from 'node:path'

const [origin, inputsFile, outFile, sdkArg] = process.argv.slice(2)
if (!/^http:\/\/127\.0\.0\.1:\d+$/.test(origin ?? '')) throw new Error('expected a loopback recorder origin')
const sdkDir = resolve(sdkArg)
const require = createRequire(`${sdkDir}/package.json`)
const pkg = require('./package.json')
if (pkg.name !== '@bsv/sdk' || pkg.version !== '4.1.1') throw new Error('this corpus requires @bsv/sdk 4.1.1')
const { AuthFetch, LockingScript, MerklePath, P2PKH, Peer, PrivateKey, ProtoWallet, Transaction, UnlockingScript } = require(sdkDir)
const inputs = JSON.parse(readFileSync(inputsFile, 'utf8'))

class StubWallet extends ProtoWallet {
  constructor (paddingBytes, toll) {
    super(PrivateKey.fromRandom())
    this.paddingBytes = paddingBytes
    this.toll = toll
  }

  async createAction ({ options, outputs }) {
    if (options.sendWith) return { sendWithResults: [{ txid: this.txid, status: 'unproven' }] }
    const parent = new Transaction()
    parent.addInput({ sourceTXID: randomBytes(32).toString('hex'), sourceOutputIndex: 0, unlockingScript: new UnlockingScript() })
    parent.addOutput({ satoshis: 1000, lockingScript: new P2PKH().lock(PrivateKey.fromRandom().toPublicKey().toAddress()) })
    parent.merklePath = new MerklePath(800000, [[{ offset: 0, hash: parent.id('hex'), txid: true }]])
    const tx = new Transaction()
    tx.addInput({ sourceTransaction: parent, sourceOutputIndex: 0, unlockingScript: new UnlockingScript() })
    const [{ satoshis, lockingScript, customInstructions }] = outputs
    tx.addOutput({ satoshis, lockingScript: LockingScript.fromHex(lockingScript) })
    // A queue toll is the sender's wallet's own output in the same payment.
    if (this.toll !== undefined) tx.addOutput({ satoshis: this.toll.sats, lockingScript: LockingScript.fromHex(this.toll.scriptHex) })
    if (this.paddingBytes > 0) {
      const padding = LockingScript.fromASM('OP_0 OP_RETURN')
      padding.writeBin(Array(this.paddingBytes).fill(0))
      tx.addOutput({ satoshis: 0, lockingScript: padding })
    }
    const beef = tx.toAtomicBEEF(false)
    const { derivationPrefix, derivationSuffix } = JSON.parse(customInstructions)
    this.payment = JSON.stringify({ derivationPrefix, derivationSuffix, transaction: Buffer.from(beef).toString('base64') })
    this.txid = tx.id('hex')
    return { txid: this.txid, tx: beef }
  }

  async abortAction () { return { aborted: true } }
}

// The exact bytes AuthFetch signs, keyed by their request ID.
const signed = new Map()
const toPeer = Peer.prototype.toPeer
Peer.prototype.toPeer = function (message, ...rest) {
  signed.set(Buffer.from(message.slice(0, 32)).toString('base64'), Buffer.from(message))
  return toPeer.call(this, message, ...rest)
}

let wire = []
async function recordingFetch (url, options) {
  const { pathname, search } = new URL(url)
  const headers = {}
  const authHeaders = []
  for (const [name, value] of Object.entries(options.headers ?? {})) {
    const lower = name.toLowerCase()
    if (lower.startsWith('x-bsv-auth-')) authHeaders.push(lower)
    else headers[lower] = String(value)
  }
  const body = options.body
  const entry = {
    method: options.method, target: pathname + search, headers, authHeaders: authHeaders.sort(),
    requestId: options.headers?.['x-bsv-auth-request-id'],
    body: body === undefined || body === null ? null : Buffer.from(typeof body === 'string' ? Buffer.from(body, 'utf8') : body).toString('base64'),
  }
  wire.push(entry)
  const response = await fetch(url, options)
  entry.status = response.status
  entry.transports = response.headers.get('x-bsv-payment-transports')
  return response
}

for (const level of ['info', 'warn', 'error']) {
  const log = console[level]
  console[level] = (...args) => { if (!String(args[0]).startsWith('[AuthFetch]')) log(...args) }
}

const json = 'application/json'
const beef = Buffer.from(inputs.beefHex, 'hex')
const beefJSON = JSON.stringify({ beef: inputs.beefHex })
const upload = JSON.stringify({ fileSize: 1024, retentionPeriod: 60 })
const renew = JSON.stringify({ uhrpUrl: inputs.uhrpUrl, additionalMinutes: 60 })
// rowVectors is one row's quirk set: the plain call, a charset type, an
// escaped query, an escaped path (when the row has one), extra signed headers
// whose localeCompare order differs from byte order, the default {} body, a
// typed-empty JSON body and an untyped zero-byte body.
function rowVectors (name, row, method, target, type, body, escapedPath) {
  const jsonBody = type === json ? body : '{"m":"hello"}'
  const list = [
    { id: `${name}-plain`, row, method, target, type, body },
    { id: `${name}-json-charset`, row, method, target, type: 'application/json; charset=utf-8', body: jsonBody },
    { id: `${name}-query-escaped`, row, method, target: target + '?note=a%20b&x=%2F', type, body },
    { id: `${name}-header-order`, row, method, target, type, body, extra: { 'x-bsv-a_b': '1', 'x-bsv-a0': '2' } },
    { id: `${name}-default-body`, row, method, target, type: json },
    { id: `${name}-typed-empty`, row, method, target, type: json, body: '' },
    { id: `${name}-zero-byte-untyped`, row, method, target, body: new Uint8Array(0) },
  ]
  if (escapedPath !== undefined) list.push({ id: `${name}-escaped-path`, row, method, target: escapedPath, type, body })
  return list
}

const vectors = [
  { id: 'upload-json', row: 'POST /upload', method: 'POST', target: '/upload', type: json, body: upload },
  { id: 'upload-json-charset', row: 'POST /upload', method: 'POST', target: '/upload', type: 'application/json; charset=utf-8', body: upload },
  { id: 'renew-json', row: 'POST /renew', method: 'POST', target: '/renew', type: json, body: renew },
  { id: 'broadcast-raw', row: 'POST /broadcast', method: 'POST', target: '/broadcast', type: 'application/octet-stream', body: new Uint8Array(beef) },
  { id: 'broadcast-json', row: 'POST /broadcast', method: 'POST', target: '/broadcast', type: json, body: beefJSON },
  { id: 'broadcast-json-charset', row: 'POST /broadcast', method: 'POST', target: '/broadcast', type: 'application/json; charset=utf-8', body: beefJSON },
  { id: 'broadcast-query', row: 'POST /broadcast', method: 'POST', target: '/broadcast?arc=true', type: 'application/octet-stream', body: new Uint8Array(beef) },
  // No Content-Type: the header transport sends none, the form labels the part application/octet-stream.
  { id: 'broadcast-raw-untyped', row: 'POST /broadcast', method: 'POST', target: '/broadcast', body: new Uint8Array(beef) },
  // More signed headers than content-type and x-bsv-payment, whose localeCompare order differs from byte order.
  { id: 'broadcast-header-order', row: 'POST /broadcast', method: 'POST', target: '/broadcast', type: 'application/octet-stream', body: new Uint8Array(beef), extra: { 'x-bsv-a_b': '1', 'x-bsv-a0': '2' } },
  { id: 'broadcast-default-body', row: 'POST /broadcast', method: 'POST', target: '/broadcast', type: json },
  { id: 'broadcast-typed-empty', row: 'POST /broadcast', method: 'POST', target: '/broadcast', type: json, body: '' },
  { id: 'broadcast-zero-byte-untyped', row: 'POST /broadcast', method: 'POST', target: '/broadcast', body: new Uint8Array(0) },
  { id: 'broadcast-no-body', row: 'POST /broadcast', method: 'POST', target: '/broadcast' },
  { id: 'data-envelope', row: 'POST /data', method: 'POST', target: '/data', type: json, body: inputs.envelope },
  { id: 'data-envelope-charset', row: 'POST /data', method: 'POST', target: '/data', type: 'application/json; charset=utf-8', body: inputs.envelope },
  { id: 'data-query-escaped', row: 'POST /data', method: 'POST', target: '/data?topic=a%20b&note=%2Fx', type: json, body: inputs.envelope },
  { id: 'data-default-body', row: 'POST /data', method: 'POST', target: '/data', type: json },
  { id: 'data-typed-empty', row: 'POST /data', method: 'POST', target: '/data', type: json, body: '' },
  { id: 'data-zero-byte-untyped', row: 'POST /data', method: 'POST', target: '/data', body: new Uint8Array(0) },
  // The step-2 rows. The relay request names the replay fixture's relay
  // destination; the queue ID is a recorded placeholder the replay maps to
  // its own queue; the side-car entry is the replay fixture's entry x.
  ...rowVectors('relay', 'POST /relay/q', 'POST', '/relay/q', json, inputs.relay),
  ...rowVectors('queue', 'POST /q/{id}', 'POST', `/q/${inputs.queueID}`, 'text/plain', 'hello queue', `/q/%${inputs.queueID.charCodeAt(0).toString(16)}${inputs.queueID.slice(1)}`),
  // A literal {} message: the same bytes as the SDK default body.
  { id: 'queue-braces', row: 'POST /q/{id}', method: 'POST', target: `/q/${inputs.queueID}`, type: json, body: '{}' },
  ...rowVectors('sidecar-fixed', '* /svc/{name}/... fixed price', 'POST', '/svc/x/items', 'text/plain', 'hello', '/svc/x/a%20b'),
  // A typed call with no body, and a typed empty body that is not JSON.
  { id: 'sidecar-fixed-typed-no-body', row: '* /svc/{name}/... fixed price', method: 'POST', target: '/svc/x/items', type: 'text/plain' },
  { id: 'sidecar-fixed-text-empty', row: '* /svc/{name}/... fixed price', method: 'POST', target: '/svc/x/items', type: 'text/plain', body: '' },
  { id: 'sidecar-delete-no-body', row: '* /svc/{name}/... fixed price', method: 'DELETE', target: '/svc/x/items' },
  ...rowVectors('sidecar-dynamic', '* /svc/{name}/... pricing=sidecar', 'PUT', '/svc/x/a', json, '{"a":1}', '/svc/x/a%20b?x=%2F'),
  { id: 'sidecar-dynamic-delete-default-body', row: '* /svc/{name}/... pricing=sidecar', method: 'DELETE', target: '/svc/x/a', type: json },
  // Fix 1 corpus gaps: a JSON type that is not lowercase, a side-car call
  // whose own body is a form (SDK 4.1.1 always pays it with a nested form,
  // paymentTransport.js preparePaymentTransport, so it has no header run), and
  // a paid queue send whose payment also carries a toll output.
  { id: 'relay-json-upper', row: 'POST /relay/q', method: 'POST', target: '/relay/q', type: 'Application/JSON', body: inputs.relay },
  { id: 'sidecar-fixed-json-upper', row: '* /svc/{name}/... fixed price', method: 'POST', target: '/svc/x/items', type: 'Application/JSON', body: '{"a":1}' },
  { id: 'sidecar-fixed-form', row: '* /svc/{name}/... fixed price', method: 'POST', target: '/svc/x/items', type: 'multipart/form-data; boundary=app-form', body: '--app-form\r\nContent-Disposition: form-data; name="file"\r\nContent-Type: text/plain\r\n\r\nhello form\r\n--app-form--\r\n', formOnly: true },
  { id: 'queue-toll', row: 'POST /q/{id}', method: 'POST', target: `/q/${inputs.queueID}`, type: 'text/plain', body: 'hello toll', toll: { scriptHex: inputs.tollScriptHex, sats: 25 } },
]

const corpus = { sdk: `${pkg.name}@${pkg.version}`, vectors: [] }
const runs = []
for (const v of vectors) {
  if (!v.formOnly) runs.push({ v, transport: 'header', limits: undefined, padding: 0 })
  runs.push({ v, transport: 'multipart', limits: { maxPaymentHeaderBytes: 1 }, padding: 0 })
}
// The default limits choose multipart on their own for a payment over 8 KiB.
for (const id of ['broadcast-raw', 'relay-plain', 'queue-plain', 'sidecar-fixed-plain', 'sidecar-dynamic-plain']) {
  runs.push({ v: vectors.find(v => v.id === id), transport: 'multipart-default-limits', limits: undefined, padding: 15 * 1024 })
}

for (const { v, transport, limits, padding } of runs) {
  wire = []
  signed.clear()
  const wallet = new StubWallet(padding, v.toll)
  const auth = new AuthFetch(wallet, undefined, undefined, undefined, {}, recordingFetch)
  const config = { method: v.method, requireMutualAuth: true, signal: AbortSignal.timeout(15000) }
  if (v.type !== undefined || v.extra !== undefined) config.headers = { ...(v.extra ?? {}) }
  if (v.type !== undefined) config.headers['content-type'] = v.type
  if ('body' in v) config.body = v.body
  if (limits !== undefined) config.paymentTransport = limits
  let status, error
  try {
    status = (await auth.fetch(origin + v.target, config)).status
  } catch (caught) {
    error = caught.code ?? String(caught.message).slice(0, 120)
  }
  const steps = wire.filter(entry => entry.target !== '/.well-known/auth').map(entry => ({
    ...entry,
    preimage: signed.get(entry.requestId)?.toString('hex') ?? null,
    requestId: undefined,
  }))
  corpus.vectors.push({ id: v.id, row: v.row, transport, payment: wallet.payment ?? null, outcome: status ?? error, steps })
}
writeFileSync(outFile, JSON.stringify(corpus, null, 1) + '\n')
console.log(`recorded ${corpus.vectors.length} vectors`)
