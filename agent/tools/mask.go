package tools

import (
	"bytes"
	"io"
	"strings"
)

func bytesReader(b []byte) io.Reader { return bytes.NewReader(b) }

// MaskVPA hides most of the local part of a payment address: "alice@alpha"
// becomes "al***@alpha". Anything that is not an address is returned as "***".
func MaskVPA(v string) string {
	if v == "" {
		return ""
	}
	local, handle, ok := strings.Cut(v, "@")
	if !ok || local == "" {
		return "***"
	}
	if len(local) <= 2 {
		return "***@" + handle
	}
	return local[:2] + "***@" + handle
}

// maskParty masks a payment address and leaves anything else (the console's
// transaction view carries bank ids, which are not personal) as it is.
func maskParty(v string) string {
	if strings.Contains(v, "@") {
		return MaskVPA(v)
	}
	return v
}
