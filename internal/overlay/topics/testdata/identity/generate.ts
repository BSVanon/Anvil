import { writeFileSync } from 'node:fs'
import { parseArgs } from 'node:util'
import { MasterCertificate } from './dist/esm/src/auth/certificates/MasterCertificate.js'
import { VerifiableCertificate } from './dist/esm/src/auth/certificates/VerifiableCertificate.js'
import { IdentityClient } from './dist/esm/src/identity/IdentityClient.js'
import { PrivateKey, Utils } from './dist/esm/src/primitives/index.js'
import { LockingScript, UnlockingScript } from './dist/esm/src/script/index.js'
import PushDrop from './dist/esm/src/script/templates/PushDrop.js'
import { Transaction } from './dist/esm/src/transaction/index.js'
import { ProtoWallet } from './dist/esm/src/wallet/ProtoWallet.js'
import type { CreateActionArgs, ProveCertificateArgs, WalletInterface } from './src/wallet/index.js'

const subject = new ProtoWallet(PrivateKey.fromRandom())
const certifier = new ProtoWallet(PrivateKey.fromRandom())
const { publicKey } = await subject.getPublicKey({ identityKey: true })
const { positionals: [hexPath, revealedPath, variant = 'published'], values } = parseArgs({
  allowPositionals: true,
  options: { locale: { type: 'string' } }
})
const locale = new Intl.Collator().resolvedOptions().locale
if (values.locale !== undefined && locale !== values.locale) {
  throw new Error(`expected locale ${values.locale}, got ${locale}; set LC_ALL before starting Node`)
}
const profileVariants = [
  'unicode-en-us', 'danish-aa', 'handle', 'handle-username', 'lowercase',
  'short-type', 'repeated-fields', 'repeated-keyring'
]
const variants = ['published', 'label', 'zero-type', 'mixed-order', 'neither-order',
  'duplicate-field', 'truncated-utf8', ...profileVariants]
if (hexPath === undefined || revealedPath === undefined || !variants.includes(variant)) {
  throw new Error('expected two output paths and an optional fixture variant')
}
const mixedOrder = ['mixed-order', 'neither-order', 'duplicate-field'].includes(variant)
const isHandle = variant === 'handle' || variant === 'handle-username'
const label = variant === 'label' ? 'Label' : mixedOrder ? 'a-field' : 'label'
let revealed: Record<string, string> = { display: 'Sample café', [label]: '✓ example' }
let hidden = variant === 'truncated-utf8' ? '�' : 'hidden'
if (variant === 'unicode-en-us') {
  revealed = { display: 'Sample café', '\u210F': '✓ example' }
  hidden = '\u1E25'
} else if (variant === 'danish-aa') {
  revealed = { display: 'Sample café', aa: '✓ example' }
} else if (variant === 'lowercase') {
  revealed = { zeta: 'Sample café', alpha: '✓ example' }
  hidden = 'beta'
} else if (isHandle) {
  // BRC-169 §4.1 defines the two handle-certificate fields.
  revealed = { handle: 'example', domain: 'example.test' }
  if (variant === 'handle-username') revealed.userName = 'Sample café'
}
const fields = isHandle ? revealed : { ...revealed, [hidden]: 'Unrevealed test field' }
if (mixedOrder) {
  // The equivalent spellings compare equal but must stay distinct and in this order.
  Object.assign(fields, { 'é': 'Composed field', 'e\u0301': 'Decomposed field', 'A_field': 'Punctuation' })
}
let type = Utils.toBase64(Array(32).fill(variant === 'zero-type' ? 0 : 1))
if (variant === 'short-type') {
  type = 'AQ==' // Deliberately outside the BRC-52 §Primitive Types 32-byte width.
} else if (isHandle) {
  type = 'XgCFdUfxEcI+3xtDjsIuSAjMl5EwzCUjsQc45ds1lC8=' // BRC-169 §4.5
}
const master = await MasterCertificate.issueCertificateForSubject(
  certifier, publicKey, fields, type,
  async () => variant === 'mixed-order' || isHandle
    ? '01' + '23'.repeat(31) + '.253'
    : '0'.repeat(64) + '.0'
)
const { masterKeyring, ...certificate } = master

const captured = new Error('offline transaction captured')
let tx: Transaction | undefined
const wallet = Object.assign(subject, {
  async proveCertificate ({ fieldsToReveal, verifier }: ProveCertificateArgs) {
    return {
      keyringForVerifier: await MasterCertificate.createKeyringForVerifier(
        subject, certificate.certifier, verifier, certificate.fields, fieldsToReveal,
        masterKeyring, certificate.serialNumber
      )
    }
  },
  async createAction ({ outputs }: CreateActionArgs) {
    if (outputs?.length !== 1) throw new Error('expected one identity output')
    const [output] = outputs
    tx = new Transaction(1, [{
      sourceTXID: '01'.repeat(32),
      sourceOutputIndex: 0,
      unlockingScript: new UnlockingScript(),
      sequence: 0xffffffff
    }], [{
      satoshis: output.satoshis,
      lockingScript: LockingScript.fromHex(output.lockingScript)
    }])
    throw captured
  }
}) as unknown as WalletInterface

try {
  await new IdentityClient(wallet).publiclyRevealAttributes(certificate, Object.keys(revealed))
} catch (error) {
  if (error !== captured) throw error
}
if (tx === undefined) throw new Error('expected a transaction')

const anyone = new ProtoWallet('anyone')
const output = tx.outputs[0]
const [originalPayload] = PushDrop.decode(output.lockingScript).fields
let payload = originalPayload
const json = Utils.toUTF8(payload)
if (variant === 'truncated-utf8') {
  const [before, after] = json.split('�')
  if (after === undefined) throw new Error('expected a replacement character in field 0')
  payload = [...Utils.toArray(before, 'utf8'), 0xe2, 0x82, ...Utils.toArray(after, 'utf8')]
  if (Utils.toUTF8(payload) !== json) throw new Error('unexpected UTF-8 replacement')
} else if (variant === 'duplicate-field') {
  payload = Utils.toArray(json.replace(/("a-field":"[^"]+")/, '$1,"a-field":"AA=="'), 'utf8')
} else if (variant === 'neither-order') {
  payload = Utils.toArray(json.replace(/"hidden":"[^"]+"/, '"hidden":"AA=="'), 'utf8')
} else if (variant === 'repeated-fields' || variant === 'repeated-keyring') {
  const member = variant === 'repeated-fields' ? 'fields' : 'keyring'
  const start = `"${member}":{`
  const repeated = json.replace(start, `"${member}":{"discarded":"AA=="},${start}`)
  if (repeated === json) throw new Error(`expected a published ${member} object`)
  payload = Utils.toArray(repeated, 'utf8')
}
const valid = !['duplicate-field', 'neither-order'].includes(variant)
if (payload !== originalPayload) {
  output.lockingScript = await new PushDrop(wallet).lock([payload], [1, 'identity'], '1', 'anyone', true)
}
const [publishedPayload, signature] = PushDrop.decode(output.lockingScript).fields
const fieldSignature = await anyone.verifySignature({
  data: publishedPayload, signature, protocolID: [1, 'identity'], keyID: '1', counterparty: publicKey
})
if (!fieldSignature.valid) throw new Error('expected a valid field signature')
const wire = JSON.parse(Utils.toUTF8(publishedPayload))
if (Object.hasOwn(wire.fields, 'discarded') || Object.hasOwn(wire.keyring, 'discarded')) {
  throw new Error('JSON.parse did not discard the earlier object')
}
const verifier = VerifiableCertificate.fromCertificate(wire, wire.keyring)
const certificateVerified = await verifier.verify().catch(() => false)
if (certificateVerified !== valid) throw new Error('unexpected certificate signature verdict')
if (valid) {
  const decrypted = await verifier.decryptFields(anyone)
  for (const [name, value] of Object.entries(revealed)) {
    if (decrypted[name] !== value) throw new Error('unexpected revealed field value')
  }
  if (Object.keys(decrypted).length !== Object.keys(revealed).length) throw new Error('unexpected revealed field count')
}
writeFileSync(hexPath, tx.toHex() + '\n')
const result = profileVariants.includes(variant)
  ? {
      txid: tx.id('hex'),
      locale,
      type: wire.type,
      fieldOrder: Object.keys(wire.fields).sort((a, b) => a.localeCompare(b)),
      certificateVerified,
      revealed
    }
  : valid ? revealed : null
writeFileSync(revealedPath, JSON.stringify(result, null, 2) + '\n')
