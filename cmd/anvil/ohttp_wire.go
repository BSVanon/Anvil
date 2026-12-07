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
	if err != nil {
		// The key directory cannot be created or the first key cannot be
		// written: OHTTP is off, the node still starts. No path or cause is
		// logged.
		log.Print("OHTTP gateway disabled: key storage is unavailable")
		return nil, nil
	}
	return gateway, nil
}
