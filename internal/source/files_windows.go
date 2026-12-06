package source

import (
	"errors"
	"io"
)

var errWindows = errors.New("release sources do not work on Windows yet")

// NewDir is not supported on Windows yet.
func NewDir(uint32) (string, error) { return "", errWindows }

func removeAll(string) error { return nil }

func readOne(string, string, int64) ([]byte, error) { return nil, errWindows }

// WriteNew is not supported on Windows yet.
func WriteNew(string, string, io.Reader, int64) (int64, error) { return 0, errWindows }
