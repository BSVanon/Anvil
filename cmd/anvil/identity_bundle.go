package main

import "github.com/BSVanon/Anvil/internal/identitybundle"

const (
	identityMinPassphrase  = identitybundle.MinPassphrase
	identityMaxBundleSize  = identitybundle.MaxBundleSize
	identityMaxFileSize    = identitybundle.MaxFileSize
	identityCanonicalRoot  = identitybundle.CanonicalRoot
	identityHeaderSize     = identitybundle.HeaderSize
	identityPayloadVersion = identitybundle.PayloadVersion
	identityEnvHeader      = identitybundle.EnvHeader
)

type (
	identityPayload    = identitybundle.Payload
	identityBundleFile = identitybundle.File
)

var (
	openIdentityPayload          = identitybundle.Open
	sealIdentityPayload          = identitybundle.Seal
	parseIdentityHeader          = identitybundle.ParseHeader
	openIdentityCiphertext       = identitybundle.OpenCiphertext
	validateIdentityPayload      = identitybundle.ValidatePayload
	validateIdentityPath         = identitybundle.ValidatePath
	identityPublicKey            = identitybundle.PublicKey
	identityWIFInEnv             = identitybundle.WIFInEnv
	identityModeFromConfig       = identitybundle.ModeFromConfig
	normalizedIdentityMode       = identitybundle.NormalizedMode
	validIdentityNode            = identitybundle.ValidNode
	canonicalIdentityEnvPath     = identitybundle.EnvPath
	canonicalIdentityConfigPath  = identitybundle.ConfigPath
	wipeIdentityPayload          = identitybundle.WipePayload
	wipeBytes                    = identitybundle.Wipe
	identityPassphraseLongEnough = identitybundle.PassphraseLongEnough

	validateIdentitySites   = identitybundle.ValidateSites
	validateIdentityConfig  = identitybundle.ValidateConfig
	safeIdentityConfigError = identitybundle.SafeConfigError
)

type identityEnvValues identitybundle.EnvValues

func (v *identityEnvValues) wipe() { (*identitybundle.EnvValues)(v).Wipe() }

func parseIdentityEnv(data []byte, allowExtras bool) (identityEnvValues, []string, error) {
	values, omitted, err := identitybundle.ParseEnv(data, allowExtras)
	return identityEnvValues(values), omitted, err
}

func buildIdentityEnv(values identityEnvValues) []byte {
	return identitybundle.BuildEnv(identitybundle.EnvValues(values))
}

type identityHeader identitybundle.Header

func newIdentityHeader() (identityHeader, error) {
	header, err := identitybundle.NewHeader()
	return identityHeader(header), err
}

func (h identityHeader) marshal() []byte { return identitybundle.Header(h).Marshal() }
