package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/BSVanon/Anvil/internal/releasechain"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
)

const (
	publishJournalVersion       = 2
	journalMACDomain            = "anvil release publish journal v2"
	maxPublishJournalData       = releasechain.MaxPublishJournalTransactions*512 + 256<<10
	legacyPublishJournalMessage = "publish journal predates release discovery; start a new publish"
)

type publishJournal struct {
	Version          int                            `json:"version"`
	Tag              string                         `json:"tag"`
	Rate             uint64                         `json:"sat_per_kb"`
	PartSize         int                            `json:"part_size"`
	FundingTxid      string                         `json:"funding_txid"`
	FundingAddress   string                         `json:"funding_address"`
	ChangeAddress    string                         `json:"change_address"`
	DiscoveryAddress string                         `json:"discovery_address,omitempty"`
	ReleaseDir       string                         `json:"release_dir"`
	ConfigPath       string                         `json:"config_path"`
	Funding          []releasechain.FundingOutpoint `json:"funding_outpoints"`
	Transactions     []journalTransaction           `json:"transactions"`
	ManifestTxid     string                         `json:"manifest_txid"`
	MAC              string                         `json:"mac"`
}

type journalTransaction struct {
	Kind          string `json:"kind"`
	Name          string `json:"name"`
	Txid          string `json:"txid"`
	Fee           uint64 `json:"fee"`
	State         string `json:"state"`
	SidecarSHA256 string `json:"sidecar_sha256"`
	SidecarSize   int64  `json:"sidecar_size"`
}

func journalFromBuild(tag string, rate uint64, partSize int, fundingTxid, fundingAddress, changeAddress, discoveryAddress, releaseDir, configPath string, built *releasechain.BuildResult) (publishJournal, error) {
	j := publishJournal{Version: publishJournalVersion, Tag: tag, Rate: rate, PartSize: partSize, FundingTxid: fundingTxid, FundingAddress: fundingAddress, ChangeAddress: changeAddress, DiscoveryAddress: discoveryAddress, ReleaseDir: releaseDir, ConfigPath: configPath, Funding: built.Funding, ManifestTxid: built.ManifestTxid}
	for _, tx := range built.Transactions {
		ef, err := hex.DecodeString(tx.EFHex)
		if err != nil {
			return publishJournal{}, fmt.Errorf("decode built EF: %w", err)
		}
		digest := sha256.Sum256(ef)
		j.Transactions = append(j.Transactions, journalTransaction{Kind: tx.Kind, Name: tx.Name, Txid: tx.Txid, Fee: tx.Fee, State: "pending", SidecarSHA256: hex.EncodeToString(digest[:]), SidecarSize: int64(len(ef))})
	}
	return j, nil
}

func deriveJournalMACKey(key *ec.PrivateKey) []byte {
	privateBytes := key.Serialize()
	defer wipeJournalBytes(privateBytes)
	h := sha256.New()
	_, _ = h.Write([]byte(journalMACDomain))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write(privateBytes)
	return h.Sum(nil)
}

func wipeJournalBytes(value []byte) {
	for i := range value {
		value[i] = 0
	}
}

func canonicalJournal(journal *publishJournal) ([]byte, error) {
	mac := journal.MAC
	journal.MAC = ""
	raw, err := json.Marshal(journal)
	journal.MAC = mac
	return raw, err
}

func journalMAC(journal *publishJournal, key []byte) ([]byte, error) {
	raw, err := canonicalJournal(journal)
	if err != nil {
		return nil, err
	}
	h := hmac.New(sha256.New, key)
	_, _ = h.Write(raw)
	return h.Sum(nil), nil
}

func sealJournal(journal *publishJournal, key []byte) error {
	journal.MAC = ""
	mac, err := journalMAC(journal, key)
	if err != nil {
		return err
	}
	journal.MAC = hex.EncodeToString(mac)
	wipeJournalBytes(mac)
	return nil
}

func loadJournal(path string, macKey []byte) (*publishJournal, error) {
	if len(macKey) == 0 {
		return nil, errors.New("publish journal MAC key is required")
	}
	raw, err := readCapped(path, maxPublishJournalData)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var journal publishJournal
	if err := dec.Decode(&journal); err != nil {
		return nil, fmt.Errorf("decode publish journal: %s", releasechain.BoundedQuote(err.Error()))
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, errors.New("data follows publish journal JSON value")
	}
	if journal.Version != publishJournalVersion {
		return nil, fmt.Errorf("unsupported publish journal version %d; want %d", journal.Version, publishJournalVersion)
	}
	if journal.DiscoveryAddress == "" {
		return nil, errors.New(legacyPublishJournalMessage)
	}
	provided, err := hex.DecodeString(journal.MAC)
	if err != nil || len(provided) != sha256.Size {
		return nil, errors.New("publish journal MAC is invalid")
	}
	expected, err := journalMAC(&journal, macKey)
	if err != nil {
		return nil, err
	}
	macOK := hmac.Equal(provided, expected)
	wipeJournalBytes(provided)
	wipeJournalBytes(expected)
	if !macOK {
		return nil, errors.New("publish journal MAC does not match the funding key")
	}
	if journal.Tag == "" || journal.Rate == 0 || journal.PartSize < 1 || journal.PartSize > releasechain.MaxPartData || journal.ManifestTxid == "" || len(journal.Transactions) == 0 || len(journal.Transactions) > releasechain.MaxPublishJournalTransactions {
		return nil, errors.New("publish journal is incomplete")
	}
	for _, tx := range journal.Transactions {
		if tx.State != "pending" && tx.State != "accepted" {
			return nil, fmt.Errorf("journal transaction %s has invalid state", releasechain.BoundedQuote(tx.Txid))
		}
	}
	return &journal, nil
}

func journalGraph(journal *publishJournal, sidecarDir string, fundingLock *script.Script, verify releaseVerifier) releasechain.JournalGraph {
	graph := releasechain.JournalGraph{Tag: journal.Tag, FundingTxid: journal.FundingTxid, ManifestTxid: journal.ManifestTxid, ChangeAddress: journal.ChangeAddress, DiscoveryAddress: journal.DiscoveryAddress, FundingLock: fundingLock, Funding: journal.Funding, SidecarDir: sidecarDir, Verify: verify}
	for _, tx := range journal.Transactions {
		graph.Transactions = append(graph.Transactions, releasechain.JournalGraphTransaction{Kind: tx.Kind, Name: tx.Name, Txid: tx.Txid, Fee: tx.Fee, SidecarSHA256: tx.SidecarSHA256, SidecarSize: tx.SidecarSize})
	}
	return graph
}
