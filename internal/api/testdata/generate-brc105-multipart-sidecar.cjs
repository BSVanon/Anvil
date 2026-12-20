// Pass the @bsv/sdk 4.1.1 dist/cjs/src/auth directory.
const { join, resolve } = require('node:path')
const sdkAuth = resolve(process.argv[2])
const { buildMultipartPayment, preparePaymentTransport, resolvePaymentTransportLimits } = require(join(sdkAuth, 'utils', 'paymentTransport.js'))

const payment = JSON.stringify({ derivationPrefix: 'aW50ZXJvcA==', derivationSuffix: 'YQ==', transaction: 'AA==' })
const contentType = 'application/json; charset=utf-8'
const vectors = [
  ['/upload', '{"fileSize":29,"retentionPeriod":60}'],
  // SHA-256 UHRP URL of the bytes "SDK multipart storage fixture".
  ['/renew', '{"uhrpUrl":"XUUHHeYvAKtZSqktrZnPco25t9abeph7NLGhpoiZNHozYe2AgU52","additionalMinutes":60}']
].map(([path, body]) => {
  // Check the exact-limit image without writing two multi-megabyte fixtures.
  // A collision-free boundary keeps the framing independent of the payment.
  const limits = resolvePaymentTransportLimits()
  const limitPayment = payment.padEnd(limits.maxPaymentBytes)
  const prepared = preparePaymentTransport(limitPayment, {
    method: 'POST', headers: { 'content-type': contentType }, body: Buffer.from(body)
  }, new Set(['header', 'multipart']), limits)
  const boundary = prepared.headers['content-type'].split('boundary=')[1]
  const compacted = Buffer.from(prepared.body).toString()
    .replace(limitPayment, payment).replaceAll(boundary, 'fixture-storage')
  const form = buildMultipartPayment(payment, { bytes: Buffer.from(body), contentType }, 65536, 'fixture-storage')
  if (compacted !== Buffer.from(form.body).toString()) throw new Error('SDK changed the limit framing')
  return { path, body, contentType: form.contentType, wire: compacted }
})

process.stdout.write(JSON.stringify({ payment, vectors }, null, 2) + '\n')
