package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/BSVanon/Anvil/internal/overlay/declared/operations"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
)

func cmdTopic(args []string) {
	if len(args) == 0 {
		printTopicUsage()
		return
	}
	fs := flag.NewFlagSet("topic "+args[0], flag.ExitOnError)
	configPath := fs.String("config", defaultConfigPath(), "path to config file")
	asJSON := fs.Bool("json", false, "print JSON")
	_ = fs.Parse(args[1:])
	cfg, err := loadConfigCLI(*configPath)
	if err != nil {
		fatal("config: " + err.Error())
	}
	if err := topicsReadHint(cfg.Node.DataDir); err != nil {
		fatal("topic: " + err.Error())
	}
	dir := filepath.Join(cfg.Node.DataDir, "topics")
	switch args[0] {
	case "list":
		state := operations.List(dir, v3engine.ReservedTopicNames())
		storage := topicStorageFromNode(cfg)
		if *asJSON {
			_ = json.NewEncoder(os.Stdout).Encode(topicListJSON{State: state, Storage: storage})
			return
		}
		for _, item := range state.Loaded {
			fmt.Printf("%s %s %s%s%s\n", item.Manager, item.Fingerprint, item.File, topicDeclarationSuffix(item), topicStorageSuffix(storage, item.Manager))
		}
		for _, item := range state.Refused {
			fmt.Printf("refused %s %s %s: %s\n", item.File, item.Code, item.Fingerprint, formatTopicLocation(item.Message, item.Location))
		}
	case "check", "add":
		if len(fs.Args()) != 1 {
			fatal("topic " + args[0] + " requires FILE")
		}
		data, err := readTopicFile(fs.Args()[0])
		if err != nil {
			fatal(formatTopicRefusal(err))
		}
		if args[0] == "check" {
			decl, fingerprint, err := operations.Check(data, dir, v3engine.ReservedTopicNames())
			if err != nil {
				fatal(formatTopicRefusal(err))
			}
			fmt.Printf("%s %s\n", decl.Manager, fingerprint)
			return
		}
		assertRootFor("anvil topic " + args[0])
		decl, fingerprint, err := operations.Add(data, dir, v3engine.ReservedTopicNames())
		if err != nil {
			fatal(formatTopicRefusal(err))
		}
		fmt.Printf("%s %s\n", decl.Manager, fingerprint)
	case "remove":
		if len(fs.Args()) != 1 {
			fatal("topic remove requires MANAGER")
		}
		assertRootFor("anvil topic " + args[0])
		if err := operations.Remove(fs.Args()[0], dir); err != nil {
			fatal(err.Error())
		}
	case "reindex", "prune":
		if len(fs.Args()) != 1 {
			fatal("topic " + args[0] + " requires MANAGER")
		}
		assertRootFor("anvil topic " + args[0])
		if err := runTopicOffline(args[0], fs.Args()[0], cfg, dir); err != nil {
			fatal(err.Error())
		}
	default:
		printTopicUsage()
	}
}

func topicDeclarationSuffix(item operations.Entry) string {
	suffix := fmt.Sprintf(" ship_advertisable=%t", item.ShipAdvertisable)
	if item.Mode != "" {
		suffix += " mode=" + string(item.Mode)
	}
	return suffix
}

func formatTopicRefusal(err error) string {
	var refusal *operations.RefusalError
	if errors.As(err, &refusal) {
		return refusal.Code + ": " + formatTopicLocation(refusal.Message, refusal.Location)
	}
	return err.Error()
}

func formatTopicLocation(message, location string) string {
	if location == "" {
		return message
	}
	return message + " at " + location
}

func readTopicFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, &operations.RefusalError{Code: "unsafe_file", Message: "declaration file cannot be read"}
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 64<<10+1))
	if err != nil {
		return nil, &operations.RefusalError{Code: "unsafe_file", Message: "declaration file cannot be read"}
	}
	return data, nil
}

func printTopicUsage() {
	fmt.Fprintln(os.Stderr, "usage: anvil topic list [--json] | check FILE | add FILE | remove MANAGER | reindex MANAGER | prune MANAGER")
	fmt.Fprintln(os.Stderr, "If prune is interrupted, run it again before adding the topic back.")
}
