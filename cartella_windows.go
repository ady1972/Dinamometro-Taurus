package main

import (
	"fmt"
	"os"
	"runtime"
	"syscall"
	"unsafe"
)

var (
	shellCOM            = syscall.NewLazyDLL("ole32.dll")
	coInitializeEx      = shellCOM.NewProc("CoInitializeEx")
	coUninitialize      = shellCOM.NewProc("CoUninitialize")
	coCreateInstance    = shellCOM.NewProc("CoCreateInstance")
	coTaskMemFree       = shellCOM.NewProc("CoTaskMemFree")
	createShellItem     = syscall.NewLazyDLL("shell32.dll").NewProc("SHCreateItemFromParsingName")
	foregroundWindow    = syscall.NewLazyDLL("user32.dll").NewProc("GetForegroundWindow")
	shellStringLength   = syscall.NewLazyDLL("kernel32.dll").NewProc("lstrlenW")
	fileOpenDialogCLSID = syscall.GUID{Data1: 0xdc1c5a9c, Data2: 0xe88a, Data3: 0x4dde, Data4: [8]byte{0xa5, 0xa1, 0x60, 0xf8, 0x2a, 0x20, 0xae, 0xf7}}
	fileOpenDialogIID   = syscall.GUID{Data1: 0xd57c7288, Data2: 0xd4ad, Data3: 0x4768, Data4: [8]byte{0xbe, 0x02, 0x9d, 0x96, 0x95, 0x32, 0xd9, 0x60}}
	shellItemIID        = syscall.GUID{Data1: 0x43826d1e, Data2: 0xe718, Data3: 0x42ee, Data4: [8]byte{0xbc, 0x55, 0xa1, 0xe2, 0x61, 0xc3, 0x7b, 0xfe}}
)

// Method indices in IFileOpenDialog and IShellItem, including inherited slots.
const (
	releaseCOMObject     = 2
	dialogShow           = 3
	dialogSetOptions     = 9
	dialogGetOptions     = 10
	dialogSetFolder      = 12
	dialogSetTitle       = 17
	dialogGetResult      = 20
	shellItemDisplayName = 5
)

type folderDialog struct {
	methods *[21]uintptr
}

type fileSystemItem struct {
	methods *[6]uintptr
}

func folderDialogError(operation string, status uintptr) error {
	if int32(status) < 0 {
		return fmt.Errorf("selettore cartelle di Windows, %s (0x%08X)", operation, uint32(status))
	}
	return nil
}

func pickReportFolder(initial string) (string, error) {
	// This is a synchronous Shell dialog. Keep creation, Show and release on
	// the same STA thread and associate the dialog with the foreground window.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	owner, _, _ := foregroundWindow.Call()

	const coinitApartmentThreaded = 2
	const clsctxInprocServer = 1
	status, _, _ := coInitializeEx.Call(0, coinitApartmentThreaded)
	if err := folderDialogError("inizializzazione", status); err != nil {
		return "", err
	}
	defer coUninitialize.Call()

	var dialog *folderDialog
	status, _, _ = coCreateInstance.Call(uintptr(unsafe.Pointer(&fileOpenDialogCLSID)), 0, clsctxInprocServer,
		uintptr(unsafe.Pointer(&fileOpenDialogIID)), uintptr(unsafe.Pointer(&dialog)))
	if err := folderDialogError("creazione", status); err != nil {
		return "", err
	}
	defer func() { syscall.SyscallN(dialog.methods[releaseCOMObject], uintptr(unsafe.Pointer(dialog))) }()

	const folderOptions = 0x00000008 | 0x00000020 | 0x00000040 | 0x00000800 // NOCHANGEDIR, PICKFOLDERS, FORCEFILESYSTEM, PATHMUSTEXIST
	var options uint32
	status, _, _ = syscall.SyscallN(dialog.methods[dialogGetOptions], uintptr(unsafe.Pointer(dialog)), uintptr(unsafe.Pointer(&options)))
	if err := folderDialogError("lettura delle opzioni", status); err != nil {
		return "", err
	}
	status, _, _ = syscall.SyscallN(dialog.methods[dialogSetOptions], uintptr(unsafe.Pointer(dialog)), uintptr(options|folderOptions))
	if err := folderDialogError("impostazione delle opzioni", status); err != nil {
		return "", err
	}

	title, _ := syscall.UTF16PtrFromString("Scegli la cartella dei rapporti LR5K")
	syscall.SyscallN(dialog.methods[dialogSetTitle], uintptr(unsafe.Pointer(dialog)), uintptr(unsafe.Pointer(title)))
	setInitialReportFolder(dialog, initial)

	const cancelled = 0x800704c7 // HRESULT_FROM_WIN32(ERROR_CANCELLED)
	status, _, _ = syscall.SyscallN(dialog.methods[dialogShow], uintptr(unsafe.Pointer(dialog)), owner)
	if uint32(status) == cancelled {
		return "", nil
	}
	if err := folderDialogError("apertura", status); err != nil {
		return "", err
	}

	var item *fileSystemItem
	status, _, _ = syscall.SyscallN(dialog.methods[dialogGetResult], uintptr(unsafe.Pointer(dialog)), uintptr(unsafe.Pointer(&item)))
	if err := folderDialogError("lettura della cartella scelta", status); err != nil {
		return "", err
	}
	defer func() { syscall.SyscallN(item.methods[releaseCOMObject], uintptr(unsafe.Pointer(item))) }()

	const sigdnFileSystemPath = 0x80058000
	var path *uint16
	status, _, _ = syscall.SyscallN(item.methods[shellItemDisplayName], uintptr(unsafe.Pointer(item)), sigdnFileSystemPath, uintptr(unsafe.Pointer(&path)))
	if err := folderDialogError("lettura del percorso", status); err != nil {
		return "", err
	}
	defer func() { coTaskMemFree.Call(uintptr(unsafe.Pointer(path))) }()
	length, _, _ := shellStringLength.Call(uintptr(unsafe.Pointer(path)))
	return syscall.UTF16ToString(unsafe.Slice(path, int(length))), nil
}

func setInitialReportFolder(dialog *folderDialog, initial string) {
	if info, err := os.Stat(initial); err != nil || !info.IsDir() {
		return
	}
	path, err := syscall.UTF16PtrFromString(initial)
	if err != nil {
		return
	}
	var item *fileSystemItem
	status, _, _ := createShellItem.Call(uintptr(unsafe.Pointer(path)), 0, uintptr(unsafe.Pointer(&shellItemIID)), uintptr(unsafe.Pointer(&item)))
	if int32(status) < 0 {
		return
	}
	defer func() { syscall.SyscallN(item.methods[releaseCOMObject], uintptr(unsafe.Pointer(item))) }()
	syscall.SyscallN(dialog.methods[dialogSetFolder], uintptr(unsafe.Pointer(dialog)), uintptr(unsafe.Pointer(item)))
}
