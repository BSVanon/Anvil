//go:build windows

package main

import "errors"

func dropTxFolderPrivileges(string) error {
	return errors.New("transaction folder commands are unsupported on this system")
}
