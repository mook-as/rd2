// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: The Rancher Desktop Authors

package appxinstall

import (
	"fmt"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// guid is the COM/WinRT GUID layout (matches Win32's GUID / IID / CLSID).
type guid struct {
	Data1 uint32
	Data2 uint16
	Data3 uint16
	Data4 [8]byte
}

// hstring is an opaque HSTRING handle, as used throughout WinRT ABI calls.
type hstring uintptr

// comObject is any COM/WinRT interface pointer.
type comObject struct {
	// the first field of every COM object is a pointer to its vtable, which must
	// start with the IUnknown methods (QueryInterface, AddRef, Release).
	vtbl *[64]uintptr
}

// vtableCall invokes the method at the given vtable slot on obj, passing
// `this` followed by args, and returns the raw HRESULT.
func (obj *comObject) call(slot int, args ...uintptr) uintptr {
	full := make([]uintptr, 0, len(args)+1)
	full = append(full, uintptr(unsafe.Pointer(obj)))
	full = append(full, args...)
	hr, _, _ := syscall.SyscallN(obj.vtbl[slot], full...)
	return hr
}

// queryInterface calls IUnknown::QueryInterface on the COM object.
func (obj *comObject) queryInterface(iid *guid) (*comObject, error) {
	var out *comObject
	hr, _, _ := syscall.SyscallN(obj.vtbl[0], uintptr(unsafe.Pointer(obj)), uintptr(unsafe.Pointer(iid)), uintptr(unsafe.Pointer(&out)))
	if err := errIfFailed(hr); err != nil {
		return nil, fmt.Errorf("QueryInterface(%v): %w", iid, err)
	}
	if out == nil {
		return nil, fmt.Errorf("QueryInterface(%v): null interface", iid)
	}
	return out, nil
}

// release calls IUnknown::Release.
func (obj *comObject) release() {
	if obj != nil {
		syscall.SyscallN(obj.vtbl[2], uintptr(unsafe.Pointer(obj)))
	}
}

var (
	modComBase                 = windows.NewLazySystemDLL("combase.dll")
	procRoInitialize           = modComBase.NewProc("RoInitialize")
	procRoActivateInstance     = modComBase.NewProc("RoActivateInstance")
	procRoGetActivationFactory = modComBase.NewProc("RoGetActivationFactory")
	procWindowsCreateString    = modComBase.NewProc("WindowsCreateString")
	procWindowsDeleteString    = modComBase.NewProc("WindowsDeleteString")
	procWindowsGetStringRawBuf = modComBase.NewProc("WindowsGetStringRawBuffer")
)

// roInitMultithreaded is RO_INIT_MULTITHREADED.
const roInitMultithreaded = 1

// initializeWinRT initializes the Windows Runtime on the calling thread (in
// the multithreaded apartment, unless the thread already belongs to one).
// Every exported entry point in this package calls this first.
func initializeWinRT() error {
	hr, _, _ := procRoInitialize.Call(roInitMultithreaded)
	switch windows.Handle(hr) {
	case windows.S_OK, windows.S_FALSE, windows.RPC_E_CHANGED_MODE:
		return nil
	default:
		return fmt.Errorf("RoInitialize: %w", hresultError(hr))
	}
}

// hresultError formats a raw HRESULT return value as an error.
func hresultError(hr uintptr) error {
	return fmt.Errorf("HRESULT 0x%08X", uint32(hr))
}

// errIfFailed turns a raw HRESULT return value into an error unless it
// indicates success.
func errIfFailed(hr uintptr) error {
	if hr&0x8000_0000 == 0 {
		return nil
	}
	return hresultError(hr)
}

// newHString creates a temporary HSTRING from a Go string. The caller must
// deleteHString it.
func newHString(s string) (hstring, error) {
	if s == "" {
		return 0, nil
	}
	u16, err := windows.UTF16FromString(s)
	if err != nil {
		return 0, fmt.Errorf("failed to UTF-16 encode string %q: %w", s, err)
	}
	var h hstring
	hr, _, _ := procWindowsCreateString.Call(
		uintptr(unsafe.Pointer(&u16[0])),
		uintptr(len(u16)),
		uintptr(unsafe.Pointer(&h)),
	)
	if err := errIfFailed(hr); err != nil {
		return 0, fmt.Errorf("WindowsCreateString(%q): %w", s, err)
	}
	return h, nil
}

// deleteHString releases an HSTRING created by newHString. Safe on the zero
// value.
func deleteHString(h hstring) {
	procWindowsDeleteString.Call(uintptr(h))
}

// hstringToString reads an HSTRING's contents without releasing it.
func hstringToString(h hstring) string {
	if h == 0 {
		return ""
	}
	var length uint32
	pStr, _, _ := procWindowsGetStringRawBuf.Call(uintptr(h), uintptr(unsafe.Pointer(&length)))
	if pStr == 0 || length == 0 {
		return ""
	}
	// pStr is the raw buffer owned by h; the go runtime can't track its lifetime
	// and `go vet` flags it as a possible unsafe pointer use because of that.
	// It is safe to use as long as we don't free the HSTRING before we do so.
	return windows.UTF16ToString(unsafe.Slice((*uint16)(unsafe.Pointer(pStr)), length))
}

// activateInstance activates a runtime class (e.g.
// "Windows.Management.Deployment.PackageManager") through its default
// constructor, returning the IInspectable/IUnknown base pointer.
func activateInstance(className string) (*comObject, error) {
	h, err := newHString(className)
	if err != nil {
		return nil, err
	}
	defer deleteHString(h)

	var instance *comObject
	hr, _, _ := procRoActivateInstance.Call(uintptr(h), uintptr(unsafe.Pointer(&instance)))
	if err := errIfFailed(hr); err != nil {
		return nil, fmt.Errorf("RoActivateInstance(%s): %w", className, err)
	}
	if instance == nil {
		return nil, fmt.Errorf("RoActivateInstance(%s): null instance", className)
	}
	return instance, nil
}

// getActivationFactory returns the activation factory for a runtime class,
// queried to the given factory interface IID.
func getActivationFactory(className string, iid *guid) (*comObject, error) {
	h, err := newHString(className)
	if err != nil {
		return nil, err
	}
	defer deleteHString(h)

	var factory *comObject
	hr, _, _ := procRoGetActivationFactory.Call(uintptr(h), uintptr(unsafe.Pointer(iid)), uintptr(unsafe.Pointer(&factory)))
	if err := errIfFailed(hr); err != nil {
		return nil, fmt.Errorf("RoGetActivationFactory(%s): %w", className, err)
	}
	if factory == nil {
		return nil, fmt.Errorf("RoGetActivationFactory(%s): null factory", className)
	}
	return factory, nil
}

// putBool invokes a boolean property-put (propput) method at the given
// vtable slot.
func putBool(obj *comObject, slot int, value bool) error {
	var v uintptr
	if value {
		v = 1
	}
	return errIfFailed(obj.call(slot, v))
}

// getString invokes a string property-get (propget) method at the given
// vtable slot, consuming (releasing) the returned HSTRING.
func getString(obj *comObject, slot int) (string, error) {
	var h hstring
	if err := errIfFailed(obj.call(slot, uintptr(unsafe.Pointer(&h)))); err != nil {
		return "", err
	}
	s := hstringToString(h)
	deleteHString(h)
	return s, nil
}

// WinRT's Windows.Foundation.AsyncStatus values.
const (
	asyncStatusStarted   = 0
	asyncStatusCompleted = 1
	asyncStatusCanceled  = 2
	asyncStatusError     = 3
)

// iidIAsyncInfo is the IID for Windows.Foundation.IAsyncInfo, used to poll
// and retrieve the error code of an outstanding async operation.
var iidIAsyncInfo = guid{Data1: 0x00000036, Data4: [8]byte{0xc0, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x46}}

// awaitAsyncOperation blocks until the async operation op (e.g. the
// IAsyncOperationWithProgress<DeploymentResult, DeploymentProgress> returned
// by AddPackageByUriAsync) reaches a terminal state, then returns its
// results via getResultsSlot (op's own GetResults() vtable slot).
//
// Status/ErrorCode live on the separate Windows.Foundation.IAsyncInfo
// interface (queried here via QueryInterface).  This polls IAsyncInfo.Status
// instead of registering a Completed callback delegate, in order to avoid
// implementing a COM callback trampoline.
func awaitAsyncOperation(op *comObject, getResultsSlot int) (*comObject, error) {
	info, err := op.queryInterface(&iidIAsyncInfo)
	if err != nil {
		return nil, fmt.Errorf("querying IAsyncInfo: %w", err)
	}
	defer info.release()

	const (
		slotStatus    = 7
		slotErrorCode = 8
	)
	for {
		var status int32
		err := errIfFailed(info.call(slotStatus, uintptr(unsafe.Pointer(&status))))
		if err != nil {
			return nil, fmt.Errorf("getting async operation status: %w", err)
		}
		switch status {
		case asyncStatusStarted:
			time.Sleep(100 * time.Millisecond)
			continue
		case asyncStatusCompleted:
			var result *comObject
			err := errIfFailed(op.call(getResultsSlot, uintptr(unsafe.Pointer(&result))))
			if err != nil {
				return nil, fmt.Errorf("getting async operation results: %w", err)
			}
			return result, nil
		default: // asyncStatusCanceled or asyncStatusError
			var errorCode uint32
			err := errIfFailed(info.call(slotErrorCode, uintptr(unsafe.Pointer(&errorCode))))
			if err != nil {
				return nil, fmt.Errorf("getting async operation error code: %w", err)
			}
			return nil, fmt.Errorf("async operation ended with status %d: %w",
				status, hresultError(uintptr(errorCode)))
		}
	}
}
