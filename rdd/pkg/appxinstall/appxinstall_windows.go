// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: The Rancher Desktop Authors

//go:build windows && (amd64 || arm64)

package appxinstall

import (
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
	"unsafe"
)

// Vtable slots below are taken from the published IDL for each interface
// (Windows.Management.Deployment.idl / Windows.Foundation.idl): every WinRT
// interface inherits IInspectable's six slots (QueryInterface, AddRef,
// Release, GetIids, GetRuntimeClassName, GetTrustLevel), so an interface's
// own members start at slot 6.
const (
	// IAddPackageOptions (05cee018-f68f-422b-95a4-66679ec77fc0).
	slotSetForceAppShutdown                      = 19
	slotSetForceTargetAppShutdown                = 21
	slotSetDeferRegistrationWhenPackagesAreInUse = 35

	// IUriRuntimeClassFactory (44a9796f-723e-4fdf-a218-033e75b0c084).
	slotCreateUri = 6

	// IPackageManager9 (1aa79035-cc71-4b2e-80a6-c7041d8579a7).
	slotAddPackageByUriAsync = 7

	// IAsyncOperationWithProgress<DeploymentResult, DeploymentProgress>
	// (5a97aab7-b6ea-55ac-a5dc-d5b164d94e94).
	slotGetResults = 10

	// IDeploymentResult (2563b9ae-b77d-4c1f-8a7b-20e6ad515ef3).
	slotErrorText = 6
)

var (
	iidIAddPackageOptions      = guid{Data1: 0x05cee018, Data2: 0xf68f, Data3: 0x422b, Data4: [8]byte{0x95, 0xa4, 0x66, 0x67, 0x9e, 0xc7, 0x7f, 0xc0}}
	iidIUriRuntimeClassFactory = guid{Data1: 0x44a9796f, Data2: 0x723e, Data3: 0x4fdf, Data4: [8]byte{0xa2, 0x18, 0x03, 0x3e, 0x75, 0xb0, 0xc0, 0x84}}
	iidIPackageManager9        = guid{Data1: 0x1aa79035, Data2: 0xcc71, Data3: 0x4b2e, Data4: [8]byte{0x80, 0xa6, 0xc7, 0x04, 0x1d, 0x85, 0x79, 0xa7}}
)

// Install registers the APPX package at packagePath as an in-place upgrade
// of the currently-installed package. This is equivalent to running
// `Add-AppxPackage` through PowerShell.
//
// packagePath must be an absolute path to a local .appx file; it is
// converted to a file:// URI internally.
func Install(packagePath string, opts Options) error {
	if err := initializeWinRT(); err != nil {
		return err
	}

	absPath, err := filepath.Abs(packagePath)
	if err != nil {
		return fmt.Errorf("resolving absolute path for %q: %w", packagePath, err)
	}

	uriFactory, err := getActivationFactory("Windows.Foundation.Uri", &iidIUriRuntimeClassFactory)
	if err != nil {
		return fmt.Errorf("getting Uri activation factory: %w", err)
	}
	defer uriFactory.release()

	packageUri, err := createUri(uriFactory, pathToFileURI(absPath))
	if err != nil {
		return fmt.Errorf("creating file URI for %q: %w", absPath, err)
	}
	defer packageUri.release()

	addOptionsObj, err := activateInstance("Windows.Management.Deployment.AddPackageOptions")
	if err != nil {
		return fmt.Errorf("creating AddPackageOptions: %w", err)
	}
	defer addOptionsObj.release()
	addOptions, err := addOptionsObj.queryInterface(&iidIAddPackageOptions)
	if err != nil {
		return fmt.Errorf("querying IAddPackageOptions: %w", err)
	}
	defer addOptions.release()

	if err := putBool(addOptions, slotSetForceAppShutdown, opts.ForceAppShutdown); err != nil {
		return fmt.Errorf("setting ForceAppShutdown: %w", err)
	}
	// The package being replaced is the one running rdd.exe itself; make sure
	// that gets shut down too, not just unrelated apps that happen to share
	// the package family.
	if err := putBool(addOptions, slotSetForceTargetAppShutdown, opts.ForceAppShutdown); err != nil {
		return fmt.Errorf("setting ForceTargetAppShutdown: %w", err)
	}

	managerObj, err := activateInstance("Windows.Management.Deployment.PackageManager")
	if err != nil {
		return fmt.Errorf("creating PackageManager: %w", err)
	}
	defer managerObj.release()
	manager9, err := managerObj.queryInterface(&iidIPackageManager9)
	if err != nil {
		return fmt.Errorf("querying IPackageManager9: %w", err)
	}
	defer manager9.release()

	operation, err := addPackageByUriAsync(manager9, packageUri, addOptions)
	if err != nil {
		return fmt.Errorf("starting AddPackageByUriAsync: %w", err)
	}
	defer operation.release()

	result, err := awaitAsyncOperation(operation, slotGetResults)
	if err != nil {
		return fmt.Errorf("installing %q: %w", absPath, err)
	}
	defer result.release()

	if errorText, textErr := getString(result, slotErrorText); textErr == nil && errorText != "" {
		return fmt.Errorf("installing %q: %s", absPath, errorText)
	}

	return nil
}

// createUri calls IUriRuntimeClassFactory::CreateUri.
func createUri(factory *comObject, uri string) (*comObject, error) {
	h, err := newHString(uri)
	if err != nil {
		return nil, err
	}
	defer deleteHString(h)

	var result *comObject
	err = errIfFailed(factory.call(slotCreateUri, uintptr(h), uintptr(unsafe.Pointer(&result))))
	if err != nil {
		return nil, err
	}
	return result, nil
}

// addPackageByUriAsync calls IPackageManager9::AddPackageByUriAsync.
func addPackageByUriAsync(manager9, packageUri, addOptions *comObject) (*comObject, error) {
	var result *comObject
	err := errIfFailed(manager9.call(slotAddPackageByUriAsync,
		uintptr(unsafe.Pointer(packageUri)),
		uintptr(unsafe.Pointer(addOptions)),
		uintptr(unsafe.Pointer(&result))))
	if err != nil {
		return nil, err
	}
	return result, nil
}

// pathToFileURI converts an absolute Windows filesystem path (e.g.
// `C:\Users\me\update.appx`) to a file:// URI understood by
// Windows.Foundation.Uri (e.g. `file:///C:/Users/me/update.appx`).
func pathToFileURI(path string) string {
	pathname := filepath.ToSlash(path)
	if !strings.HasPrefix(pathname, "/") {
		pathname = "/" + pathname
	}
	return (&url.URL{Scheme: "file", Path: pathname}).String()
}
