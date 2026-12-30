package proxy

import (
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

// unpacked returns body without its compression, and whether that is all of it. When it cannot
// be unpacked completely, open is false and it stays as far as it could be.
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
	packed := bytes.NewReader(body)
	switch encoding {
	case "gzip", "x-gzip", "deflate":
		r, err = inflater(packed, body, encoding == "deflate")
	case "br":
		r = brotli.NewReader(packed)
	case "zstd":
		var z *zstd.Decoder
		z, err = zstd.NewReader(packed, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxWindow(8<<20))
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
	// deflate stops at its end without a word about what comes after it.
	return found[:min(len(found), bodyLimit)], err == nil && len(found) <= bodyLimit && packed.Len() == 0, true
}

// inflater goes by the first bytes: servers mix the three formats up. The third has none of
// its own, so any text would be taken for it if raw did not say that it can be there.
func inflater(r *bytes.Reader, body []byte, raw bool) (io.Reader, error) {
	if len(body) > 1 && body[0] == 0x1f && body[1] == 0x8b {
		return gzip.NewReader(r)
	}
	if len(body) > 1 && body[0]&0x0f == 8 && (int(body[0])<<8|int(body[1]))%31 == 0 {
		return zlib.NewReader(r)
	}
	if !raw {
		return nil, gzip.ErrHeader
	}
	return flate.NewReader(r), nil
}
