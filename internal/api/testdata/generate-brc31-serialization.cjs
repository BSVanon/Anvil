// Pass the root of the installed @bsv/sdk 4.1.1 package.
const { join, resolve } = require('node:path')
const sdk = resolve(process.argv[2])
const { version } = require(join(sdk, 'package.json'))
if (version !== '4.1.1') throw new Error(`Expected SDK 4.1.1, got ${version}`)
if (Intl.Collator().resolvedOptions().locale !== 'en-US') throw new Error('Run with an en-US locale')
const { AuthFetch, PrivateKey, ProtoWallet } = require(sdk)

async function main () {
  // Public test scalars. The client treats the server's session nonce as opaque.
  const sender = new ProtoWallet(new PrivateKey(1))
  const server = new ProtoWallet(new PrivateKey(2))
  const { publicKey: senderKey } = await sender.getPublicKey({ identityKey: true })
  const { publicKey: serverKey } = await server.getPublicKey({ identityKey: true })
  const challenge = Buffer.from('fixture-session!')
  const { hmac } = await server.createHmac({
    protocolID: [1, 'server hmac'], keyID: challenge.toString(), data: [...challenge], counterparty: 'self'
  })
  const yourNonce = Buffer.concat([challenge, Buffer.from(hmac)]).toString('base64')

  const orderHeaders = { 'x-bsv-a0': 'zero', 'x-bsv-a_': 'underscore' }
  const alphabet = "!#$%&'*+-.0123456789^_`abcdefghijklmnopqrstuvwxyz|~"
  const allHeaders = Object.fromEntries([...alphabet].map((c, i) => [`x-bsv-a${c}`, String(i)]))
  const multipart = {
    ...orderHeaders, 'content-type': 'multipart/form-data; boundary=fixture'
  }
  const ipv6 = '/admin/sites/%5B2001%3Adb8%3A%3A1%5D'
  const entries = [
    ['space', 'GET', '/svc/x/a%20b'],
    ['ipv6-delete', 'DELETE', ipv6],
    ['dns', 'GET', '/admin/sites/example.org/dns'],
    ['header-order', 'POST', '/svc/x/order', { ...allHeaders, 'x-bsv-a': 'prefix', authorization: 'Fixture', 'content-type': 'text/plain' }, 'body bytes'],
    ['query', 'GET', '/svc/x/query?q=a%20b&n=%2f&n=2'],
    ['plain', 'GET', '/svc/x/plain'],
    ['peer-delete', 'DELETE', `/admin/peers/${serverKey}`, orderHeaders],
    ['ipv6-dns', 'GET', '/admin/sites/2001%3Adb8%3A%3A1/dns'],
    ['space-ordered', 'GET', '/svc/x/a%20b', orderHeaders],
    ['ipv6-delete-ordered', 'DELETE', ipv6, orderHeaders],
    ['ipv6-dns-ordered', 'GET', '/admin/sites/2001%3Adb8%3A%3A1/dns', orderHeaders],
    ['multipart-ordered', 'POST', '/svc/x/a%20b', multipart, '--fixture\r\nContent-Disposition: form-data; name="part"\r\n\r\nbytes\r\n--fixture--\r\n'],
    ['multipart-stripped', 'POST', '/svc/x/a%20b', multipart, '--fixture--\r\n', 'multipart/form-data']
  ]
  const json = { ...orderHeaders, 'content-type': 'application/json' }
  const bindingEntries = [
    ['json-object', 'POST', '/svc/x/order', json, '{}'],
    ['json-empty', 'POST', '/svc/x/order', json, ''],
    ['out-of-alphabet', 'GET', '/svc/x/order', { ...orderHeaders, 'x-bsv-é0': 'zero', 'x-bsv-é1': 'one' }]
  ]

  const fetch = new AuthFetch(sender)
  const vectors = []
  for (const [i, [name, method, target, headers = { 'x-bsv-fixture': 'value' }, body, signedContentType]] of [...entries, ...bindingEntries].entries()) {
    const requestID = Buffer.alloc(32, i + 1)
    const nonce = Buffer.alloc(32, 32 + i).toString('base64')
    const signedHeaders = signedContentType ? { ...headers, 'content-type': signedContentType } : headers
    const writer = await fetch.serializeRequest(method, signedHeaders, body, new URL(`https://node.test${target}`), [...requestID])
    const preimage = Buffer.from(writer.toArray())
    const { signature } = await sender.createSignature({
      data: [...preimage], protocolID: [2, 'auth message signature'], keyID: `${nonce} ${yourNonce}`, counterparty: serverKey
    })
    vectors.push({ name, method, target, headers, body, requestID: requestID.toString('base64'), nonce,
      preimage: preimage.toString('base64'), signature: Buffer.from(signature).toString('hex') })
  }
  const bindingVectors = vectors.splice(entries.length)
  process.stdout.write(JSON.stringify({ version, senderIdentity: senderKey, serverIdentity: serverKey, yourNonce, vectors, bindingVectors }, null, 2) + '\n')
}

main().catch(err => { console.error(err); process.exitCode = 1 })
