package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/threads3/coder/internal/gitproject"
	"github.com/threads3/coder/internal/workspace"
)

// Keep only the changes needed to reconstruct the original and most recently
// integrated trees. Unchanged files stay in the operator's existing Git DB.
// This record is never sent to a peer or exposed by a paired API.
type projectRecord struct {
	Origin      workspace.ProjectOrigin
	Destination string
	Checkout    gitproject.Checkout
	Base        string
	BaseTree    string
	BaseDigest  string
	BaseNames   []string
	Submission  string
	Start       gitproject.Tree
	Last        *projectMerge
	Pending     *projectIntent
}
type projectMerge struct {
	Resume   *projectAttempt
	Context  *projectContext
	Combined int
	Task     string
	Turn     string
	Digest   string
	Delta    gitproject.Tree
	Count    int
	Kept     int
	At       time.Time
}
type projectIntent struct {
	Next     projectMerge
	Checkout gitproject.Checkout
	Index    string
	Names    []string
	Before   string
	After    string
}

func projectHash(fields ...string) string {
	data, _ := json.Marshal(fields)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (c serviceControl) projectPath(key string) (string, error) {
	if !validRevisionKey(key, "git") {
		return "", errProjectMissing
	}
	dir := filepath.Join(c.state, "threads3", "sessions", "service", "git-handoffs")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return "", errProjectMissing
	}
	return filepath.Join(dir, key+".json.gz"), nil
}

func (c serviceControl) storeProject(data projectRecord) error {
	path, err := c.projectPath(data.Origin.Key)
	if err != nil {
		return err
	}
	var buffer bytes.Buffer
	archive, _ := gzip.NewWriterLevel(&buffer, gzip.BestSpeed)
	if err = json.NewEncoder(archive).Encode(data); err != nil {
		return err
	}
	if err = archive.Close(); err != nil {
		return err
	}
	if err := workspace.WriteFileAtomic(path, buffer.Bytes()); err != nil {
		return err
	}
	c.rememberProject(data)
	return nil
}

func (c serviceControl) loadProject(key string) (projectRecord, error) {
	var data projectRecord
	path, err := c.projectPath(key)
	if err != nil {
		return data, err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return data, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return data, errProjectMissing
	}
	file, err := os.Open(path)
	if err != nil {
		return data, err
	}
	defer file.Close()
	archive, err := gzip.NewReader(file)
	if err != nil {
		return data, err
	}
	defer archive.Close()
	limited := io.LimitReader(archive, 4*projectWireLimit)
	decoder := json.NewDecoder(limited)
	if err = decoder.Decode(&data); err != nil || decoder.Decode(new(any)) != io.EOF || data.Origin.Key != key {
		return data, errProjectMissing
	}
	return data, nil
}

func (c serviceControl) reserveProject(ctx context.Context, data projectRecord) error {
	unlock, err := workspace.LockProvisioningCache(ctx, c.state, "git"+data.Origin.Key)
	if err != nil {
		return err
	}
	defer func() { _ = unlock() }()
	old, err := c.loadProject(data.Origin.Key)
	if errors.Is(err, os.ErrNotExist) {
		return c.storeProject(data)
	}
	if err != nil || old.Origin != data.Origin || old.Destination != data.Destination || old.Checkout != data.Checkout ||
		old.Base != data.Base || old.BaseTree != data.BaseTree || old.BaseDigest != data.BaseDigest || old.Submission != data.Submission {
		return gitproject.ErrChanged
	}
	return nil
}

// Called under the record and checkout locks. A lost response or shutdown
// must never be an instruction to run the patch a second time.
func (c serviceControl) reconcileProject(ctx context.Context, record *projectRecord) error {
	p := record.Pending
	if p == nil {
		return nil
	}
	digest, err := gitproject.WorkDigest(ctx, p.Checkout, p.Index, p.Names)
	if err != nil {
		return errProjectUnknown
	}
	switch digest {
	case p.After:
		record.Last = &p.Next
	case p.Before: // No change survived. Require a fresh review.
	default:
		return errProjectUnknown
	}
	record.Pending = nil
	if err = c.storeProject(*record); err != nil {
		return errProjectUnknown
	}
	return nil
}
