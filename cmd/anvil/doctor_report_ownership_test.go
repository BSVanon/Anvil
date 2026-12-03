package main

import (
	"errors"
	"os"
	"os/user"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
)

func TestDoctorOwnershipUsesDaemonIdentityNotCaller(t *testing.T) {
	cfg := &config.Config{}
	daemon := baseDoctorInputs(cfg)
	if !daemon.CheckOwnership || daemon.DaemonUID != uint32(os.Geteuid()) {
		t.Fatalf("daemon ownership input = enabled:%v uid:%d, caller euid=%d", daemon.CheckOwnership, daemon.DaemonUID, os.Geteuid())
	}
	original := lookupDoctorDaemonUser
	t.Cleanup(func() { lookupDoctorDaemonUser = original })
	lookupDoctorDaemonUser = func(string) (*user.User, error) {
		return &user.User{Uid: "4242"}, nil
	}
	cli := cliDoctorInputs(cfg)
	if !cli.CheckOwnership || cli.DaemonUID != 4242 {
		t.Fatalf("CLI ownership input = enabled:%v uid:%d, want daemon uid 4242", cli.CheckOwnership, cli.DaemonUID)
	}
	lookupDoctorDaemonUser = func(string) (*user.User, error) { return nil, errors.New("absent") }
	cli = cliDoctorInputs(cfg)
	if cli.CheckOwnership {
		t.Fatal("CLI enabled ownership when the daemon account was unavailable")
	}
}
