package proxy

import (
	"bufio"
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"io"
	"strings"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"
)

// mostEncodings is how often a body may be packed. curl has the same limit.
const mostEncodings = 5

// unpacked returns body without its compression, and whether that is all of it. What cannot
// be unpacked stays as it is, and open is false.
func unpacked(body []byte, encoding string) (found []byte, whole, open bool) {
	encodings := strings.Split(encoding, ",")
	whole, open = true, len(encodings) <= mostEncodings
	for i := len(encodings) - 1; open && i >= 0; i-- { // the last one was applied last
		var all bool
		body, all, open = unpackedOnce(body, encodings[i])
		whole = whole && all
	}
	return body, whole, open
}

// unpackedOnce has a limit for the result, as a few kilobytes can unpack to gigabytes.
func unpackedOnce(body []byte, encoding string) (found []byte, whole, open bool) {
	encoding = strings.ToLower(strings.TrimSpace(encoding))
	if len(body) == 0 || encoding == "" || encoding == "identity" {
		return body, true, true
	}
	var r io.Reader
	var err error
	switch encoding {
	case "gzip", "x-gzip", "deflate":
		r, err = inflater(body)
	case "br":
		r = brotli.NewReader(bytes.NewReader(body))
	case "zstd":
		var z *zstd.Decoder
		z, err = zstd.NewReader(bytes.NewReader(body), zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxWindow(8<<20))
		if err == nil {
			defer z.Close()
			r = z
		}
	default:
		return body, true, false
	}
	if err != nil {
		return body, true, false
	}
	found, err = io.ReadAll(io.LimitReader(r, bodyLimit+1))
	if len(found) == 0 && err != nil {
		return body, true, false
	}
	return found[:min(len(found), bodyLimit)], err == nil && len(found) <= bodyLimit, true
}

// inflater goes by the first bytes: servers mix the three formats up.
func inflater(body []byte) (io.Reader, error) {
	r := bufio.NewReader(bytes.NewReader(body))
	if len(body) > 1 && body[0] == 0x1f && body[1] == 0x8b {
		return gzip.NewReader(r)
	}
	if len(body) > 1 && body[0]&0x0f == 8 && (int(body[0])<<8|int(body[1]))%31 == 0 {
		return zlib.NewReader(r)
	}
	return flate.NewReader(r), nil
}
