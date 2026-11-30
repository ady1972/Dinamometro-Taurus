package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"math"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

var (
	shellExecute   = syscall.NewLazyDLL("shell32.dll").NewProc("ShellExecuteW")
	messageBox     = syscall.NewLazyDLL("user32.dll").NewProc("MessageBoxW")
	queryDosDevice = syscall.NewLazyDLL("kernel32.dll").NewProc("QueryDosDeviceW")
)

func displayMessage(message string, style uintptr) {
	title, _ := syscall.UTF16PtrFromString("Archivio prove LR5K")
	body, _ := syscall.UTF16PtrFromString(message)
	messageBox.Call(0, uintptr(unsafe.Pointer(body)), uintptr(unsafe.Pointer(title)), style)
}

func listPorts() ([]string, error) {
	for size := 4096; size <= 1<<20; size *= 2 {
		buffer := make([]uint16, size)
		length, _, err := queryDosDevice.Call(0, uintptr(unsafe.Pointer(&buffer[0])), uintptr(size))
		if length == 0 {
			if err == syscall.ERROR_INSUFFICIENT_BUFFER {
				continue
			}
			return nil, err
		}
		var ports []string
		start := 0
		for end, char := range buffer[:length] {
			if char != 0 {
				continue
			}
			if end == start {
				break
			}
			name := syscall.UTF16ToString(buffer[start:end])
			if comName.MatchString(name) {
				ports = append(ports, name)
			}
			start = end + 1
		}
		slices.Sort(ports)
		return ports, nil
	}
	return nil, fmt.Errorf("elenco porte COM troppo grande")
}

func showPorts() error {
	ports, err := listPorts()
	if err != nil {
		return err
	}
	if len(ports) == 0 {
		displayMessage("Windows non mostra porte COM.", 0x40)
		return nil
	}
	displayMessage("Porte COM rilevate da Windows:\n"+strings.Join(ports, ", "), 0x40)
	return nil
}

func openViewer() error {
	cache, err := os.UserCacheDir()
	if err != nil {
		return err
	}
	path, err := writeViewer(cache)
	if err != nil {
		return err
	}
	return openBrowserTarget(path)
}

func openBrowserTarget(path string) error {
	target, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	result, _, _ := shellExecute.Call(0, 0, uintptr(unsafe.Pointer(target)), 0, 0, 1)
	if result <= 32 {
		return fmt.Errorf("Windows non ha aperto l'interfaccia (codice %d). Aprila con Edge:\n%s", result, path)
	}
	return nil
}

func acquireLoad(args []string) (runErr error) {
	flags := flag.NewFlagSet("LR5K.exe --acquisisci", flag.ContinueOnError)
	portName := flags.String("porta", "", "porta Windows del convertitore, per esempio COM6")
	duration := flags.Duration("durata", 30*time.Second, "durata dell'ascolto, per esempio 30s")
	area := flags.Float64("area", 0, "sezione iniziale del provino in mm², facoltativa")
	output := flags.String("output", "", "percorso del nuovo file CSV")
	startReadings := flags.Bool("avvia-letture", false, "verifica LR5K v7.5 e prova ad avviare il flusso delle misure")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	name := strings.ToUpper(strings.TrimSpace(*portName))
	if !comName.MatchString(name) || flags.NArg() != 0 {
		return fmt.Errorf("specifica la porta del convertitore con --porta COM6 o con il numero assegnato da Windows")
	}
	if *duration <= 0 || *area < 0 || math.IsInf(*area, 0) || math.IsNaN(*area) {
		return fmt.Errorf("durata o sezione del provino non valida")
	}
	if *output == "" {
		*output = "LR5K-" + time.Now().Format("20060102-150405") + ".csv"
	}

	port, err := openLR5KPort(name, *startReadings)
	if err != nil {
		return err
	}
	defer port.close()

	interrupt, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	linePolicy := "DTR/RTS da driver"
	if *startReadings {
		fmt.Printf("Verifica del modello su %s a 9600 bps, 8N1.\n", name)
		identityContext, cancelIdentity := context.WithTimeout(interrupt, 3*time.Second)
		err := startLR5KReadings(identityContext, port)
		cancelIdentity()
		if err != nil {
			return err
		}
		defer func() {
			if err := stopLR5KReadings(port); err != nil {
				runErr = errors.Join(runErr, err)
				return
			}
			fmt.Println("Fine letture confermata. Chiusura della porta COM.")
		}()
		fmt.Println("LR5K v7.5 identificata. Richiesta di avvio delle letture inviata.")
		linePolicy = "DTR/RTS attivi"
	}
	file, err := os.OpenFile(*output, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(interrupt, *duration)
	defer cancel()

	fmt.Printf("Ascolto su %s a 9600 bps, 8N1, %s (%s). Ctrl+C per terminare.\n", name, linePolicy, *duration)
	result, recordErr := recordLoad(ctx, port, file, os.Stdout, *area, nil)
	if err := errors.Join(recordErr, file.Close()); err != nil {
		return fmt.Errorf("acquisizione interrotta dopo %d campioni: %w", result.samples, err)
	}
	if result.samples == 0 {
		return fmt.Errorf("porta aperta, nessun campione LR5K decodificato (%d byte ricevuti)", result.bytes)
	}
	fmt.Printf("%d campioni registrati in %s. Picco %s N", result.samples, *output, italianDecimal(result.peak, 2))
	if *area > 0 {
		fmt.Printf(" (%s N/mm²)", italianDecimal(result.peak / *area, 2))
	}
	fmt.Println()
	fmt.Printf("Byte ricevuti %d. Ultimo campione %s prima della fine dell'ascolto.\n",
		result.bytes, result.silence.Round(100*time.Millisecond))
	return nil
}

func run() error {
	switch {
	case len(os.Args) == 1:
		return runLR5KDesktop(openBrowserTarget, listPorts, func(name string) (livePort, error) {
			return openLR5KPort(name, true)
		}, openExtensometerPort, pickReportFolder, pickArchiveFile)
	case len(os.Args) == 2 && os.Args[1] == "--archivio":
		return openViewer()
	case len(os.Args) == 2 && os.Args[1] == "--porte":
		return showPorts()
	case os.Args[1] == "--acquisisci":
		return acquireLoad(os.Args[2:])
	default:
		return fmt.Errorf("avvia LR5K.exe per aprire lo storico, usa --porte per le porte COM oppure --acquisisci --help per acquisire il carico")
	}
}

func main() {
	if err := run(); err != nil {
		if len(os.Args) > 1 && os.Args[1] == "--acquisisci" {
			fmt.Fprintln(os.Stderr, err)
		} else {
			displayMessage(err.Error(), 0x10)
		}
		os.Exit(1)
	}
}
