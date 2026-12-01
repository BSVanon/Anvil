package main

import "golang.org/x/sys/unix"

// txFolderPathOpenFlag opens a directory only as a path reference.
const txFolderPathOpenFlag = unix.O_PATH
