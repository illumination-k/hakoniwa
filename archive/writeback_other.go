//go:build !linux

package archive

func finishWriteback(string) error { return nil }
