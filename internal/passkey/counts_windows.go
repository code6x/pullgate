package passkey

import "errors"

var errWindows = errors.New("the level signed is not built for Windows")

func lockCounts(string) (func(), error) { return nil, errWindows }
func readCounts(string) ([]byte, error) { return nil, errWindows }
func writeCounts(string, []byte) error  { return errWindows }
