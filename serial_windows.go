package main

import (
	"fmt"
	"syscall"
	"unsafe"
)

var serialKernel = syscall.NewLazyDLL("kernel32.dll")
var getCommState = serialKernel.NewProc("GetCommState")
var setCommState = serialKernel.NewProc("SetCommState")
var setCommTimeouts = serialKernel.NewProc("SetCommTimeouts")

// serialDCB has the Windows DCB memory layout.
type serialDCB struct {
	length, baudRate, flags               uint32
	reserved, xonLimit, xoffLimit         uint16
	byteSize, parity, stopBits            byte
	xonChar, xoffChar, errorChar, eofChar byte
	eventChar                             byte
	reserved1                             uint16
}

type serialTimeouts struct {
	readInterval, readMultiplier, readConstant uint32
	writeMultiplier, writeConstant             uint32
}

type comPort syscall.Handle

func openLR5KPort(name string, startReadings bool) (comPort, error) {
	access := uint32(syscall.GENERIC_READ)
	var controlLines *uint32
	if startReadings {
		access |= syscall.GENERIC_WRITE
		enabled := uint32(1<<4 | 1<<12) // DTR and RTS enabled.
		controlLines = &enabled
	}
	return openCOMPort(name, access, 9600, controlLines)
}

func openExtensometerPort(name string) (livePort, error) {
	// Match the ESP32 reader: 115200 8N1, no flow control, RTS and DTR disabled.
	disabled := uint32(0)
	return openCOMPort(name, syscall.GENERIC_READ|syscall.GENERIC_WRITE, 115200, &disabled)
}

func openCOMPort(name string, access, baudRate uint32, controlLines *uint32) (comPort, error) {
	path, err := syscall.UTF16PtrFromString(`\\.\` + name)
	if err != nil {
		return 0, err
	}
	handle, err := syscall.CreateFile(path, access, 0, nil, syscall.OPEN_EXISTING, 0, 0)
	if err != nil {
		return 0, fmt.Errorf("apertura %s: %w", name, err)
	}
	port := comPort(handle)
	if err := port.configure(baudRate, controlLines); err != nil {
		port.close()
		return 0, err
	}
	return port, nil
}

func (p comPort) configure(baudRate uint32, controlLines *uint32) error {
	var state serialDCB
	state.length = uint32(unsafe.Sizeof(state))
	if ok, _, err := getCommState.Call(uintptr(p), uintptr(unsafe.Pointer(&state))); ok == 0 {
		return fmt.Errorf("lettura configurazione COM: %w", err)
	}

	const binaryMode = 1
	const dtrAndRTSPolicies = 3<<4 | 3<<12
	// Preserve the adapter's DTR/RTS policies and avoid automatic XON/XOFF bytes.
	state.flags = state.flags&dtrAndRTSPolicies | binaryMode
	if controlLines != nil {
		state.flags = binaryMode | *controlLines
	}
	state.baudRate = baudRate
	state.byteSize, state.parity, state.stopBits = 8, 0, 0
	state.xonChar, state.xoffChar = 0x11, 0x13
	timeouts := serialTimeouts{readInterval: 5, readConstant: 100, writeConstant: 500}
	if ok, _, err := setCommTimeouts.Call(uintptr(p), uintptr(unsafe.Pointer(&timeouts))); ok == 0 {
		return fmt.Errorf("impostazione timeout COM: %w", err)
	}
	if ok, _, err := setCommState.Call(uintptr(p), uintptr(unsafe.Pointer(&state))); ok == 0 {
		return fmt.Errorf("configurazione COM a %d 8N1: %w", baudRate, err)
	}
	return nil
}

func (p comPort) Read(buffer []byte) (int, error) {
	var received uint32
	err := syscall.ReadFile(syscall.Handle(p), buffer, &received, nil)
	return int(received), err
}

func (p comPort) Write(buffer []byte) (int, error) {
	var sent uint32
	err := syscall.WriteFile(syscall.Handle(p), buffer, &sent, nil)
	return int(sent), err
}

func (p comPort) close() error {
	return syscall.CloseHandle(syscall.Handle(p))
}
