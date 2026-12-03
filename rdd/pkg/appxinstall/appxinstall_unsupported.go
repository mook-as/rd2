// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: The Rancher Desktop Authors

//go:build !windows || (!amd64 && !arm64)

package appxinstall

// Install returns ErrUnsupported on this platform, without doing anything else.
func Install(string, Options) error {
	return ErrUnsupported
}
