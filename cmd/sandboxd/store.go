package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"
)

// Outstanding jobs describe a previous process's work. Retrying one could
// repeat changes in its workspace, so recovery only records the interruption.
func (s *service) restore() error {
	if s.cfg.StateFile == "" {
		return nil
	}
	f, err := os.Open(s.cfg.StateFile)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	if err := decodeOne(f, &s.jobs); err != nil {
		return err
	}
	if s.jobs == nil {
		return errors.New("expected a job snapshot")
	}
	for id, j := range s.jobs {
		if j.ID != id || j.ID == "" {
			return errors.New("invalid job identifier in snapshot")
		}
		if j.Ended.IsZero() {
			j.State = "interrupted"
			j.Ended = time.Now().UTC()
		}
		// Apply the current retention budget even after a configuration change.
		if int64(len(j.Stdout))+int64(len(j.Stderr)) > s.cfg.MaxOutputBytes {
			j.Stdout = bytes.Clone(j.Stdout[:min(int64(len(j.Stdout)), s.cfg.MaxOutputBytes)])
			j.Stderr = bytes.Clone(j.Stderr[:min(int64(len(j.Stderr)), s.cfg.MaxOutputBytes-int64(len(j.Stdout)))])
			j.Truncated = true
		}
		s.jobs[id] = j
	}
	s.trim()
	return s.save()
}

// save replaces one private snapshot after writing all bytes to stable storage.
// The caller holds the service lock or is still starting.
func (s *service) save() error {
	if s.cfg.StateFile == "" {
		return nil
	}
	dir := filepath.Dir(s.cfg.StateFile)
	f, err := os.CreateTemp(dir, ".sandboxd-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err = json.NewEncoder(f).Encode(s.jobs); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err = os.Rename(f.Name(), s.cfg.StateFile); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
