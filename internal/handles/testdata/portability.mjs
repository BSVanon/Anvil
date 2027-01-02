import { createHash } from 'node:crypto'
import { readFileSync } from 'node:fs'
import { resolve } from 'node:path'
import { pathToFileURL } from 'node:url'

const [sdk, ...files] = process.argv.slice(2)
const { VerifiableCertificate } = await import(pathToFileURL(resolve(
  sdk, 'dist/esm/src/auth/certificates/VerifiableCertificate.js'
)))
const schemas = [['domain', 'handle'], ['domain', 'handle', 'userName']]
const result = {
  locale: new Intl.Collator().resolvedOptions().locale,
  fieldOrders: schemas.map(fields => fields.sort((a, b) => a.localeCompare(b))),
  certificates: {}
}
for (const file of files) {
  const bytes = readFileSync(new URL(file + '.emitted.json', import.meta.url))
  const wire = JSON.parse(bytes)
  const cert = VerifiableCertificate.fromCertificate(wire, wire.keyring)
  result.certificates[file] = {
    sha256: createHash('sha256').update(bytes).digest('hex'),
    verified: await cert.verify()
  }
}
console.log(JSON.stringify(result))
