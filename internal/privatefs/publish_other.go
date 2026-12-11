//go:build !linux && !darwin

package privatefs

func RenameNew(string, string) error { return ErrUnsafePath }
