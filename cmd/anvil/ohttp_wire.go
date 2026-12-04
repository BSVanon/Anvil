package main

import (
	"errors"
	"log"
	"path/filepath"
	"time"

	"github.com/BSVanon/Anvil/internal/ohttpgateway"
)

func (rt *nodeRuntime) openOHTTP() (*ohttpgateway.Gateway, error) {
	cfg := rt.cfg.OHTTP
	if !cfg.Enabled {
		return nil, nil
	}
	gateway, err := ohttpgateway.Open(filepath.Join(rt.cfg.Node.DataDir, "ohttp"), ohttpgateway.Options{
		Grace: time.Duration(cfg.KeyGraceMinutes) * time.Minute, PerMinute: cfg.PerMinute,
		Warn: func(message string) { log.Print(message) },
	})
	if errors.Is(err, ohttpgateway.ErrKeyUnreadable) {
		log.Print("OHTTP gateway disabled: key file is unreadable")
		return nil, nil
	}
	return gateway, err
}
