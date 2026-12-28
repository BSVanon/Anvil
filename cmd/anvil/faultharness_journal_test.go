package main

import (
	"bytes"
	"fmt"
	"sync"
	"syscall"

	levelstorage "github.com/syndtr/goleveldb/leveldb/storage"
)

type faultKind uint8

const (
	faultNoFault faultKind = iota
	faultFullDisk
	faultStop
	faultPowerLoss
)

type faultStep string

const (
	faultBeforeWrite faultStep = "before journal write"
	faultAfterWrite  faultStep = "after journal write"
	faultBeforeSync  faultStep = "before journal sync"
	faultAfterSync   faultStep = "after journal sync"
	faultReady       faultStep = "after OnSteakReady"
	faultAdmission   faultStep = "after OnAdmission"
	faultSuccess     faultStep = "after submit success"
)

type faultJournal struct {
	mu    sync.Mutex
	armed bool
	at    int
	fault faultKind
	hit   bool
	steps []faultStep
	onCut func([]faultStep)
}

func (j *faultJournal) arm(fault faultKind, at int, onCut func([]faultStep)) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.armed, j.fault, j.at, j.onCut = true, fault, at, onCut
	j.hit, j.steps = false, nil
}

func (j *faultJournal) disarm() []faultStep {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.armed = false
	return j.steps
}

func (j *faultJournal) step(step faultStep) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.stepLocked(step)
}

func (j *faultJournal) stepLocked(step faultStep) error {
	if !j.armed {
		return nil
	}
	j.steps = append(j.steps, step)
	if len(j.steps) != j.at {
		return nil
	}
	j.hit = true
	if j.onCut != nil {
		j.onCut(j.steps)
	}
	if j.fault == faultFullDisk {
		return fmt.Errorf("%s: %w", step, syscall.ENOSPC)
	}
	panic("fault stop returned")
}

type faultDisk struct {
	levelstorage.Storage
	journal *faultJournal
}

func (d faultDisk) Create(fd levelstorage.FileDesc) (levelstorage.Writer, error) {
	w, err := d.Storage.Create(fd)
	if err != nil || fd.Type != levelstorage.TypeJournal {
		return w, err
	}
	return &faultJournalWriter{Writer: w, journal: d.journal}, nil
}

type faultJournalWriter struct {
	levelstorage.Writer
	journal *faultJournal
	tail    bytes.Buffer
}

func (w *faultJournalWriter) Write(p []byte) (int, error) {
	j := w.journal
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := j.stepLocked(faultBeforeWrite); err != nil {
		return 0, err
	}
	var n int
	var err error
	if j.armed && j.fault == faultPowerLoss {
		n, err = w.tail.Write(p)
	} else {
		n, err = w.Writer.Write(p)
	}
	if err == nil {
		_ = j.stepLocked(faultAfterWrite)
	}
	return n, err
}

func (w *faultJournalWriter) Sync() error {
	j := w.journal
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := j.stepLocked(faultBeforeSync); err != nil {
		return err
	}
	if _, err := w.tail.WriteTo(w.Writer); err != nil {
		return err
	}
	if err := w.Writer.Sync(); err != nil {
		return err
	}
	return j.stepLocked(faultAfterSync)
}
