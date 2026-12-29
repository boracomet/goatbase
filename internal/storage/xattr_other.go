//go:build !linux && !darwin

package storage

import "os"

// Without extended attributes the metadata in the database is used.
func setAttr(string, string, string) {}
func getAttr(string, string) string  { return "" }
func inode(os.FileInfo) uint64       { return 0 }
