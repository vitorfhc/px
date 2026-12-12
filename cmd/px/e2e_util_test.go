//go:build e2e

package main

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"
)

func base64std(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

func gz(b []byte) []byte {
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	w.Write(b)
	w.Close()
	return buf.Bytes()
}

func br(b []byte) []byte {
	var buf bytes.Buffer
	w := brotli.NewWriter(&buf)
	w.Write(b)
	w.Close()
	return buf.Bytes()
}

func zst(b []byte) []byte {
	e, _ := zstd.NewWriter(nil)
	return e.EncodeAll(b, nil)
}
