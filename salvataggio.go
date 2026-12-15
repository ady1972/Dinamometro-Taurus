package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/pdfcpu/pdfcpu/pkg/api"
)

func validReportLot(lot string) bool {
	if lot == "" || strings.Trim(lot, " .") != lot ||
		strings.ContainsAny(lot, `<>:"/\|?*`) || strings.ContainsFunc(lot, unicode.IsControl) {
		return false
	}
	device, _, _ := strings.Cut(lot, ".")
	switch strings.ToUpper(strings.TrimSpace(device)) {
	case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$",
		"COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9", "COM¹", "COM²", "COM³",
		"LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9", "LPT¹", "LPT²", "LPT³":
		return false
	}
	return true
}

func (s seriesStore) saveJob(folder string, confirmed bool) (reportFiles, error) {
	lot := s.Job.Lot
	if !validReportLot(lot) {
		return reportFiles{}, fmt.Errorf("il numero di lotto non può essere usato come nome di file Windows")
	}
	name := lot
	if s.Job.PartControl != "" {
		name = s.Job.Material + "-" + lot
		if !validReportLot(name) {
			return reportFiles{}, fmt.Errorf("il nome Articolo-Lotto non può essere usato come nome di file Windows")
		}
		folder = filepath.Join(folder, "ARTICOLI")
	}
	dataFolder := filepath.Join(folder, "dati")
	files := reportFiles{PDF: filepath.Join(folder, name+".pdf"), CSV: filepath.Join(dataFolder, name+".csv")}
	pdfExists, err := reportExists(files.PDF)
	if err != nil {
		return files, err
	}
	csvExists, err := reportExists(files.CSV)
	if err != nil {
		return files, err
	}
	if !confirmed && (pdfExists || csvExists) {
		files.ConfirmPDF, files.ConfirmCSV = pdfExists, csvExists
		return files, nil
	}
	if err := os.MkdirAll(dataFolder, 0700); err != nil {
		return files, err
	}
	pdf, err := s.jobPDF()
	if err != nil {
		return files, err
	}
	pdfTemp, err := stageReport(files.PDF, func(w io.Writer) error {
		if !pdfExists {
			_, err := w.Write(pdf)
			return err
		}
		existing, err := os.Open(files.PDF)
		if err != nil {
			return err
		}
		defer existing.Close()
		api.DisableConfigDir()
		return api.MergeRaw([]io.ReadSeeker{existing, bytes.NewReader(pdf)}, w, false, nil)
	})
	if err != nil {
		return files, fmt.Errorf("preparazione del PDF: %w", err)
	}
	defer os.Remove(pdfTemp)
	csvTemp, err := stageReport(files.CSV, s.writeJobCSV)
	if err != nil {
		return files, err
	}
	defer os.Remove(csvTemp)
	var csvBackup string
	if csvExists {
		csvBackup, err = stageReport(files.CSV, func(w io.Writer) error {
			file, err := os.Open(files.CSV)
			if err != nil {
				return err
			}
			defer file.Close()
			_, err = io.Copy(w, file)
			return err
		})
		if err != nil {
			return files, err
		}
	}
	if err := os.Rename(csvTemp, files.CSV); err != nil {
		if csvExists {
			os.Remove(csvBackup)
		}
		return files, err
	}
	if err := os.Rename(pdfTemp, files.PDF); err != nil {
		if csvExists {
			if rollbackErr := os.Rename(csvBackup, files.CSV); rollbackErr != nil {
				return files, errors.Join(err, fmt.Errorf("ripristino del CSV: %w (copia precedente: %s)", rollbackErr, csvBackup))
			}
			return files, err
		}
		return files, errors.Join(err, os.Remove(files.CSV))
	}
	if csvExists {
		os.Remove(csvBackup)
	}
	files.Appended = pdfExists
	return files, nil
}

func reportExists(path string) (bool, error) {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, fmt.Errorf("il percorso non è un file regolare: %s", path)
	}
	return true, nil
}

func stageReport(path string, write func(io.Writer) error) (string, error) {
	file, err := os.CreateTemp(filepath.Dir(path), ".lr5k-*")
	if err != nil {
		return "", err
	}
	err = write(file)
	if err == nil {
		err = file.Sync()
	}
	if err := errors.Join(err, file.Close()); err != nil {
		os.Remove(file.Name())
		return "", err
	}
	return file.Name(), nil
}
