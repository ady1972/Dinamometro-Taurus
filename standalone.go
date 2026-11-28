package main

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
)

//go:embed lettore-windap.html
var viewerTemplate []byte

//go:embed logo-taurus-sages.png
var companyLogo []byte

var viewer = bytes.ReplaceAll(viewerTemplate, []byte(`src="logo-taurus-sages.png"`),
	[]byte(`src="data:image/png;base64,`+base64.StdEncoding.EncodeToString(companyLogo)+`"`))

func writeViewer(cache string) (string, error) {
	version := sha256.Sum256(viewer)
	dir := filepath.Join(cache, "ArchivioProveLR5K", fmt.Sprintf("%x", version[:12]))
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	path := filepath.Join(dir, "archivio-prove.html")
	if existing, err := os.ReadFile(path); err == nil && bytes.Equal(existing, viewer) {
		return path, nil
	}
	file, err := os.CreateTemp(dir, "archivio-*.tmp")
	if err != nil {
		return "", err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(viewer)
	closeErr := file.Close()
	if writeErr != nil {
		return "", writeErr
	}
	if closeErr != nil {
		return "", closeErr
	}
	if err := os.Rename(file.Name(), path); err != nil {
		if existing, readErr := os.ReadFile(path); readErr != nil || !bytes.Equal(existing, viewer) {
			return "", err
		}
	}
	return path, nil
}
