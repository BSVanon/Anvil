package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sync"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
)

const advertUsage = "usage: anvil advert list [--json] | revoke (--stale | --outpoint TXID.VOUT ...) [--dry-run] | revoke --identity-bundle FILE (--all | --outpoint TXID.VOUT ...) [--dry-run] | drop-import TXID [-config PATH]"

func cmdAdvert(args []string) {
	prompt := func(stderr io.Writer) ([]byte, error) {
		return identityCommandPassphrase(os.Stdin, stderr, false, false)
	}
	if err := runAdvertCommand(args, os.Stdout, os.Stderr, prompt); err != nil {
		fatal(err.Error())
	}
}

func runAdvertCommand(args []string, stdout, stderr io.Writer, prompt func(io.Writer) ([]byte, error)) error {
	if len(args) == 0 {
		return errors.New(advertUsage)
	}
	flags := newWalletFlags("advert " + args[0])
	flags.fs.SetOutput(stderr)
	switch args[0] {
	case "list":
		if err := flags.fs.Parse(args[1:]); err != nil {
			return err
		}
		if flags.fs.NArg() != 0 {
			return errors.New(advertUsage)
		}
		_, node, err := loadWalletNode(*flags.configPath)
		if err != nil {
			return err
		}
		status, raw, err := node.call(http.MethodGet, "/admin/adverts", nil, walletReadTimeout)
		if err != nil {
			return err
		}
		var listing api.AdvertList
		if status != http.StatusOK {
			if status != http.StatusServiceUnavailable || json.Unmarshal(raw, &listing) != nil || listing.Journal != "blocked" {
				return node.routeError(status, raw)
			}
		}
		if *flags.jsonOut {
			_, err = stdout.Write(raw)
			return err
		}
		if json.Unmarshal(raw, &listing.Adverts) != nil && json.Unmarshal(raw, &listing) != nil {
			return errors.New("invalid advertisement list response")
		}
		if listing.Journal == "blocked" {
			if _, err := fmt.Fprintln(stderr, "Advertisement revocation journal is blocked"); err != nil {
				return err
			}
		}
		if err := printAdvertRows(stdout, listing.Adverts); err != nil {
			return err
		}
		for _, withdrawal := range listing.Withdrawals {
			if _, err := fmt.Fprintf(stdout, "Withdrawal %s  %s  chain %s\n", withdrawal.TxID, withdrawal.State, withdrawal.Chain); err != nil {
				return err
			}
		}
		return nil
	case "revoke":
		return runAdvertRevoke(flags, args[1:], stdout, stderr, prompt)
	case "drop-import":
		return runAdvertDropImport(flags, args[1:], stdout)
	default:
		return errors.New(advertUsage)
	}
}

func runAdvertRevoke(flags walletFlags, args []string, stdout, stderr io.Writer, prompt func(io.Writer) ([]byte, error)) error {
	var request struct {
		api.AdvertRevokeSelection
		Bundle     []byte          `json:"identity_bundle,omitempty"`
		Passphrase json.RawMessage `json:"passphrase,omitempty"`
	}
	flags.fs.BoolVar(&request.Stale, "stale", false, "revoke stale-domain and surplus advertisements")
	flags.fs.BoolVar(&request.All, "all", false, "revoke all spendable advertisements for the retired identity")
	flags.fs.BoolVar(&request.DryRun, "dry-run", false, "show the selection and estimated transaction fee")
	bundle := flags.fs.String("identity-bundle", "", "encrypted retired identity export")
	flags.fs.Func("outpoint", "TXID.VOUT to revoke, repeatable", func(value string) error {
		request.Outpoints = append(request.Outpoints, value)
		return nil
	})
	if err := flags.fs.Parse(args); err != nil {
		return err
	}
	retired := *bundle != ""
	_, valid := request.ParseOutpoints(retired)
	if flags.fs.NArg() != 0 || !valid {
		return errors.New(advertUsage)
	}
	_, node, err := loadWalletNode(*flags.configPath)
	if err != nil {
		return err
	}
	var payload any = request
	if retired {
		request.Bundle, _, err = readIdentityRegular(*bundle, "identity bundle", identityMaxBundleSize)
		if err != nil {
			return err
		}
		defer clear(request.Bundle)
		passphrase, err := prompt(stderr)
		if err != nil {
			return err
		}
		request.Passphrase, err = json.Marshal(string(passphrase))
		clear(passphrase)
		if err != nil {
			return errors.New("could not encode the bundle passphrase")
		}
		defer clear(request.Passphrase)
		encoded, err := json.Marshal(request)
		if err != nil {
			return errors.New("could not encode the revoke request")
		}
		secret := &advertSecretBody{reader: bytes.NewReader(encoded), data: encoded}
		defer secret.Close()
		payload = secret
		node.client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	}
	status, raw, err := node.call(http.MethodPost, "/admin/adverts/revoke", payload, walletSendTimeout)
	if err != nil {
		return err
	}
	if status != http.StatusOK && status != http.StatusAccepted {
		return node.routeError(status, raw)
	}
	if *flags.jsonOut {
		_, err = stdout.Write(raw)
		return err
	}
	var result api.AdvertRevokeResult
	if err := json.Unmarshal(raw, &result); err != nil {
		return errors.New("invalid advertisement revoke response")
	}
	if result.Status == "pending" {
		_, err := fmt.Fprintf(stdout, "Revocation %s is pending\n", result.TxID)
		return err
	}
	if request.DryRun {
		if err := printAdvertRows(stdout, result.Selection); err != nil {
			return err
		}
		_, err := fmt.Fprintf(stdout, "Estimated transaction fee %d satoshis\n", result.FeeSatoshis)
		return err
	}
	if _, err := fmt.Fprintf(stdout, "Revoked %d advertisements in %s, fee %d satoshis\n", len(result.Revoked), result.TxID, result.FeeSatoshis); err != nil {
		return err
	}
	for _, outpoint := range result.Revoked {
		if _, err := fmt.Fprintln(stdout, outpoint); err != nil {
			return err
		}
	}
	return nil
}

func printAdvertRows(stdout io.Writer, rows []federation.OwnedAdvertisement) error {
	for _, row := range rows {
		if _, err := fmt.Fprintf(stdout, "%s\t%s\t%s\t%s\t%s\n", row.Protocol, row.TopicOrService, row.Domain, row.Outpoint, row.State); err != nil {
			return err
		}
	}
	return nil
}

// advertSecretBody owns the encoded request until the transport closes it.
// A concurrent request cancellation can close the body while it is read.
type advertSecretBody struct {
	mu     sync.Mutex
	reader *bytes.Reader
	data   []byte
}

func (b *advertSecretBody) Read(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.reader.Read(p)
}

func (b *advertSecretBody) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	clear(b.data)
	b.reader.Reset(nil)
	b.data = nil
	return nil
}
