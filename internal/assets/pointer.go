package assets

import (
	"errors"
	"strconv"
	"strings"
)

const pointerLimit = 1024

type pointer struct {
	path       string
	oid        string
	size       int64
	raw        []byte
	executable bool
}

func parsePointer(raw []byte) (pointer, bool, error) {
	lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	version := strings.TrimSuffix(lines[0], "\r")
	switch version {
	case "version https://git-lfs.github.com/spec/v1",
		"version https://hawser.github.com/spec/v1",
		"version http://git-media.io/v/2":
	default:
		return pointer{}, false, nil
	}
	// Extension pointers may require transforms after reading the object.
	if len(lines) != 3 {
		return pointer{}, true, errors.New("malformed LFS pointer or unsupported pointer extension")
	}
	oid, hasOID := strings.CutPrefix(strings.TrimSuffix(lines[1], "\r"), "oid sha256:")
	if !hasOID || len(oid) != 64 || !lowerHex(oid) {
		return pointer{}, true, errors.New("invalid LFS pointer object ID")
	}
	sizeText, hasSize := strings.CutPrefix(strings.TrimSuffix(lines[2], "\r"), "size ")
	size, err := strconv.ParseUint(sizeText, 10, 63)
	if !hasSize || err != nil {
		return pointer{}, true, errors.New("invalid LFS pointer size")
	}
	return pointer{oid: oid, size: int64(size), raw: raw}, true, nil
}

func lowerHex(value string) bool {
	for _, c := range value {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}
