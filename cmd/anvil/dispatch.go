package main

import (
	"fmt"

	anvilversion "github.com/BSVanon/Anvil/internal/version"
)

func dispatch(args []string) bool {
	if len(args) == 0 {
		return false
	}
	switch args[0] {
	case "deploy":
		cmdDeploy(args[1:])
		return true
	case "config":
		cmdConfig(args[1:])
		return true
	case "doctor":
		cmdDoctor(args[1:])
		return true
	case "token":
		cmdToken(args[1:])
		return true
	case "info":
		cmdInfo(args[1:])
		return true
	case "upgrade":
		cmdUpgrade(args[1:])
		return true
	case "release":
		cmdRelease(args[1:])
		return true
	case "overlay-migrate":
		cmdOverlayMigrate(args[1:])
		return true
	case "prune-ads":
		cmdPruneAds(args[1:])
		return true
	case "gateway":
		cmdGateway(args[1:])
		return true
	case "wallet":
		cmdWallet(args[1:])
		return true
	case "advert":
		cmdAdvert(args[1:])
		return true
	case "identity":
		cmdIdentity(args[1:])
		return true
	case "txfolder":
		cmdTxFolder(args[1:])
		return true
	case "topic":
		cmdTopic(args[1:])
		return true
	case "topic-rule":
		cmdTopicRule(args[1:])
		return true
	case "box":
		cmdBox(args[1:])
		return true
	case "push":
		cmdPush(args[1:])
		return true
	case "alerts":
		cmdAlerts(args[1:])
		return true
	case "watch":
		cmdWatch(args[1:])
		return true
	case "storage":
		cmdStorage(args[1:])
		return true
	case "channels":
		cmdChannels(args[1:])
		return true
	case "brc105":
		cmdBRC105(args[1:])
		return true
	case "sidecar":
		cmdSidecar(args[1:])
		return true
	case "ohttp":
		cmdOHTTP(args[1:])
		return true
	case "version", "--version", "-v":
		// Minimal output so diagnostics.BinaryVersion() can parse the
		// on-disk binary's version without starting the full node.
		fmt.Println("anvil v" + anvilversion.Version)
		return true
	case "help", "--help", "-h":
		cmdHelp(args[1:])
		return true
	}
	return false
}
