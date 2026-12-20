// Run with Node and pass the @bsv/sdk 4.1.1 dist/cjs/src/auth directory.
const { join, resolve } = require('node:path')
const sdkAuth = resolve(process.argv[2])
const { AuthFetch } = require(join(sdkAuth, 'clients', 'AuthFetch.js'))

async function main () {
  const boundary = 'fixture-105'
  const url = new URL('https://node.invalid/upload?mode=one')
  const method = 'POST'
  const requestID = Buffer.from(Array.from({ length: 32 }, (_, index) => index))
  const headers = {
    'content-type': `multipart/form-data; boundary="${boundary}"`,
    'x-bsv-topic': 'fixture'
  }
  const body = [
    `--${boundary}`,
    'Content-Disposition: form-data; name="x-bsv-payment"',
    'Content-Type: application/json',
    '',
    '{"derivationPrefix":"aW50ZXJvcA==","derivationSuffix":"YQ==","transaction":"AA=="}',
    `--${boundary}`,
    'Content-Disposition: form-data; name="body"',
    'Content-Type: application/json; charset=utf-8',
    '',
    '{"fileSize":42,"retentionPeriod":60}',
    `--${boundary}--`,
    ''
  ].join('\r\n')
  const writer = await new AuthFetch({}).serializeRequest(method, headers, Buffer.from(body), url, requestID)
  process.stdout.write(JSON.stringify({
    note: 'Produced by @bsv/sdk 4.1.1 AuthFetch.serializeRequest using generate-multipart.cjs.',
    method,
    target: url.pathname + url.search,
    headers,
    body,
    requestID: requestID.toString('base64'),
    preimage: Buffer.from(writer.toArray()).toString('base64')
  }, null, 2) + '\n')
}

main().catch(error => { console.error(error); process.exitCode = 1 })
