package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	bsvscript "github.com/bsv-blockchain/go-sdk/script"

	"github.com/BSVanon/Anvil/internal/config"
)

type guidedDeps struct {
	in       io.Reader
	out      io.Writer
	env      func(string) string
	poll     func(string, time.Duration) (int, error)
	sleep    func(time.Duration)
	now      func() time.Time
	terminal bool
	maxWait  time.Duration
}

type guidedAnswers struct {
	mode, apiHost, peers, tos, email, name, seed string
	unattended                                   bool
}

type guidedLayout struct {
	configPath, envPath      string
	statusURL, displayStatus string
	apiBase, explorerHost    string
	meshPort, apiPort        string
}

var openGuidedTerminal = func() (io.ReadWriteCloser, error) {
	return os.OpenFile("/dev/tty", os.O_RDWR, 0)
}

var guidedPollStatus = pollLocalHeaderHeight
var guidedSleep = time.Sleep
var guidedWaitSeconds = 300
var guidedAddressFromPublicKey = bsvscript.NewAddressFromPublicKey

func cmdDeployGuided(options deployOptions) {
	if err := validateGuidedOptions(options); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	deps, closeTTY, err := productionGuidedDeps()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer closeTTY()
	answers, err := collectGuidedAnswers(&deps)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	options, err = applyGuidedAnswers(options, answers, deps.env("ANVIL_AUTO_UPDATE") == "1")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	showInstallStart(deps)
	deployOutput, err := runGuidedDeploy(options)
	if err != nil {
		fmt.Fprint(os.Stderr, deployOutput)
		fmt.Fprintln(os.Stderr, "guided deploy:", err)
		os.Exit(1)
	}
	explorerGatewayHost := ""
	if answers.mode == "gateway" {
		explorerGatewayHost = answers.apiHost
	}
	layout, err := loadGuidedLayout(options.configDir, explorerGatewayHost)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	showInstallComplete(deps, filepath.Dir(layout.configPath))
	if err := showGuidedAfterDeploy(deps, answers, layout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func productionGuidedDeps() (guidedDeps, func(), error) {
	deps := guidedDeps{out: os.Stdout, env: os.Getenv, poll: guidedPollStatus, sleep: guidedSleep, maxWait: time.Duration(guidedWaitSeconds) * time.Second, now: time.Now}
	if os.Getenv("ANVIL_UNATTENDED") == "1" {
		return deps, func() {}, nil
	}
	tty, err := openGuidedTerminal()
	if err != nil {
		return guidedDeps{}, func() {}, errors.New("no terminal to read from, and ANVIL_UNATTENDED is not set; set ANVIL_UNATTENDED=1 and answer every question by environment variable: ANVIL_MODE=standard or ANVIL_MODE=gateway (gateway also needs ANVIL_API_HOST). See the Install section of README.md")
	}
	deps.in, deps.out, deps.terminal = tty, tty, true
	return deps, func() { _ = tty.Close() }, nil
}

func collectGuidedAnswers(deps *guidedDeps) (guidedAnswers, error) {
	if deps.in != nil {
		if _, ok := deps.in.(*bufio.Reader); !ok {
			deps.in = bufio.NewReader(deps.in)
		}
	}
	a := guidedAnswers{mode: deps.env("ANVIL_MODE"), apiHost: deps.env("ANVIL_API_HOST"), peers: deps.env("ANVIL_GATEWAY_PEERS"), tos: deps.env("ANVIL_ACME_ACCEPT_TOS"), email: deps.env("ANVIL_ACME_EMAIL"), name: deps.env("ANVIL_NAME"), seed: deps.env("ANVIL_SEED"), unattended: deps.env("ANVIL_UNATTENDED") == "1"}
	if a.unattended {
		if a.mode == "" {
			return a, errors.New("ANVIL_UNATTENDED=1 requires ANVIL_MODE (standard or gateway)")
		}
		if a.mode == "gateway" && a.apiHost == "" {
			return a, errors.New("ANVIL_UNATTENDED=1 with ANVIL_MODE=gateway requires ANVIL_API_HOST")
		}
	} else if !deps.terminal {
		return a, errors.New("no terminal to read from, and ANVIL_UNATTENDED is not set; set ANVIL_UNATTENDED=1 and provide ANVIL_MODE. See the Install section of README.md")
	}

	showWelcome(*deps)
	if err := pauseGuided(*deps); err != nil {
		return a, err
	}
	if !a.unattended && a.mode == "" {
		showNodeType(*deps)
		choice, err := readLine(deps.in, deps.out, "  Choice [1]: ")
		if err != nil {
			return a, err
		}
		if strings.TrimSpace(choice) == "2" {
			a.mode = "gateway"
		} else {
			a.mode = "standard"
		}
	}
	if !a.unattended && a.mode == "gateway" && a.apiHost == "" {
		var err error
		a.apiHost, err = readLine(deps.in, deps.out, "  Gateway API host (the domain or IP this node will be reached at): ")
		if err != nil {
			return a, err
		}
	}
	if a.mode != "standard" && a.mode != "gateway" {
		return a, fmt.Errorf("ANVIL_MODE must be standard or gateway (got: %s)", a.mode)
	}
	if a.mode == "gateway" && a.apiHost == "" {
		return a, errors.New("gateway mode needs an API host (ANVIL_API_HOST, or answer the prompt above)")
	}
	if a.mode != "gateway" && (a.tos != "" || a.email != "") {
		return a, errors.New("ANVIL_ACME_ACCEPT_TOS and ANVIL_ACME_EMAIL require ANVIL_MODE=gateway")
	}
	if a.mode == "standard" && a.seed == "" {
		a.seed = config.DefaultMeshSeed
	}
	if a.mode == "gateway" {
		a.seed = ""
	}
	return a, nil
}

func applyGuidedAnswers(options deployOptions, a guidedAnswers, autoUpdate bool) (deployOptions, error) {
	options.guided = false
	options.mode = a.mode
	if a.name != "" {
		options.nodeName = a.name
	}
	if a.mode == "gateway" {
		options.apiHost = a.apiHost
		if a.peers != "" {
			options.gatewayPeers = a.peers
		}
		if a.tos != "" {
			value, err := strconv.ParseBool(a.tos)
			if err != nil {
				return options, fmt.Errorf("ANVIL_ACME_ACCEPT_TOS: %w", err)
			}
			options.acmeAcceptTOS, options.acmeAcceptTOSSet = value, true
		}
		if a.email != "" {
			options.acmeEmail, options.acmeEmailSet = a.email, true
		}
	} else if a.seed != "" {
		options.seedPeer = a.seed
	}
	options.autoUpdate = options.autoUpdate || autoUpdate
	return options, nil
}

func validateGuidedOptions(options deployOptions) error {
	if options.dryRun {
		return errors.New("guided deploy does not support --dry-run")
	}
	if options.nodes != "a" {
		return errors.New("guided deploy supports only --nodes a")
	}
	return nil
}

func readLine(in io.Reader, out io.Writer, prompt string) (string, error) {
	if _, err := fmt.Fprint(out, prompt); err != nil {
		return "", err
	}
	reader, ok := in.(*bufio.Reader)
	if !ok {
		reader = bufio.NewReader(in)
	}
	line, err := reader.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	if err != nil && len(line) == 0 {
		return "", errors.New("terminal closed before the guided install completed")
	}
	return strings.TrimSpace(line), nil
}

func loadGuidedLayout(configDir, gatewayAPIHost string) (guidedLayout, error) {
	configPath := filepath.Join(configDir, "node-a.toml")
	b, err := os.ReadFile(configPath)
	if err != nil {
		return guidedLayout{}, fmt.Errorf("could not read deployed config at %s", configPath)
	}
	effective, err := config.Parse(b)
	if err != nil {
		return guidedLayout{}, fmt.Errorf("could not parse deployed config at %s", configPath)
	}
	statusURL, err := statusURLForListen(effective.Node.APIListen)
	if err != nil {
		return guidedLayout{}, fmt.Errorf("deployed config has an invalid node.api_listen at %s", configPath)
	}
	parsedStatus, _ := url.Parse(statusURL)
	apiPort := parsedStatus.Port()
	meshPort, err := listenPort(effective.Node.Listen)
	if err != nil {
		return guidedLayout{}, fmt.Errorf("deployed config has an invalid node.listen at %s", configPath)
	}
	addrs, _ := net.InterfaceAddrs()
	return guidedLayout{
		configPath:    configPath,
		envPath:       filepath.Join(filepath.Dir(configPath), "node-a.env"),
		statusURL:     statusURL,
		displayStatus: statusURL,
		apiBase:       strings.TrimSuffix(statusURL, "/status"),
		explorerHost:  resolveExplorerHost(gatewayAPIHost, effective.Node.PublicURL, addrs),
		meshPort:      meshPort,
		apiPort:       apiPort,
	}, nil
}

func resolveExplorerHost(gatewayAPIHost, publicURL string, addrs []net.Addr) string {
	if host := hostOnly(gatewayAPIHost); host != "" {
		return host
	}
	if parsed, err := url.Parse(publicURL); err == nil && parsed.Hostname() != "" {
		return parsed.Hostname()
	}
	for _, addr := range addrs {
		ip, _, err := net.ParseCIDR(addr.String())
		if err == nil && ip.IsGlobalUnicast() {
			return ip.String()
		}
	}
	return "<your-ip>"
}

func hostOnly(value string) string {
	value = strings.TrimSpace(value)
	if strings.Contains(value, "://") {
		if parsed, err := url.Parse(value); err == nil {
			return parsed.Hostname()
		}
	}
	if host, _, err := net.SplitHostPort(value); err == nil {
		return host
	}
	if net.ParseIP(strings.Trim(value, "[]")) != nil {
		return strings.Trim(value, "[]")
	}
	return value
}

func listenPort(address string) (string, error) {
	_, port, err := net.SplitHostPort(address)
	return port, err
}

func showGuidedAfterDeploy(deps guidedDeps, a guidedAnswers, layout guidedLayout) error {
	identity, address, err := guidedIdentity(layout.envPath)
	if err != nil {
		return err
	}
	showIdentity(deps, layout.envPath, identity, a.unattended)
	if !a.unattended {
		for {
			value, err := readLine(deps.in, deps.out, "  Type SAVED once you have backed up your key: ")
			if err != nil {
				return errors.New("identity backup acknowledgement was not received")
			}
			if value == "SAVED" || value == "saved" {
				break
			}
			fmt.Fprintln(deps.out, "  Back it up with the command above, then type SAVED to continue.")
		}
	}
	if a.mode == "gateway" {
		showGatewayFundingSkip(deps.out, layout.configPath)
	} else {
		showFunding(deps, layout.configPath, address)
		if err := pauseGuided(deps); err != nil {
			return err
		}
	}
	sync := showHeaderProgress(deps, layout.statusURL, layout.displayStatus)
	deps.sleep(2 * time.Second)
	showFinal(deps, a.mode, layout, identity, address, sync)
	return nil
}

func guidedIdentity(envPath string) (string, string, error) {
	b, err := os.ReadFile(envPath)
	if err != nil {
		return "", "", fmt.Errorf("could not load node identity from %s", envPath)
	}
	for _, line := range strings.Split(string(b), "\n") {
		if !strings.HasPrefix(line, "ANVIL_IDENTITY_WIF=") {
			continue
		}
		key, err := ec.PrivateKeyFromWif(strings.TrimPrefix(line, "ANVIL_IDENTITY_WIF="))
		if err != nil {
			return "", "", fmt.Errorf("could not load node identity from %s", envPath)
		}
		addr, err := guidedAddressFromPublicKey(key.PubKey(), true)
		if err != nil {
			return "", "", fmt.Errorf("could not load node identity from %s", envPath)
		}
		return fmt.Sprintf("%x", key.PubKey().Compressed()), addr.AddressString, nil
	}
	return "", "", fmt.Errorf("could not load node identity from %s", envPath)
}

func pollLocalHeaderHeight(url string, remaining time.Duration) (int, error) {
	timeout := minDuration(3*time.Second, remaining)
	client := http.Client{Timeout: timeout}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	var status struct {
		Headers struct {
			Height int `json:"height"`
		} `json:"headers"`
	}
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("status returned %s", resp.Status)
	}
	if err := json.NewDecoder(resp.Body).Decode(&status); err != nil {
		return 0, err
	}
	return status.Headers.Height, nil
}
