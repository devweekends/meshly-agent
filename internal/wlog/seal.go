package wlog

import (
	"bytes"
	"compress/flate"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
)

var sealMagic = []byte("MWS1")

// AAD binds a sealed batch to its VPS and its place in the log: it can't be
// passed off as another VPS's, or as another stretch of the same log.
func AAD(vps string, from, to uint64) string {
	return fmt.Sprintf("meshly-vps-log:%s:%d-%d", vps, from, to)
}

// SealBatch compresses an encoded batch and seals it with key (the VPS's 32-byte
// copy key), AES-256-GCM with a random nonce.
func SealBatch(key []byte, aad string, plain []byte) ([]byte, error) {
	var z bytes.Buffer
	zw, err := flate.NewWriter(&z, flate.BestSpeed)
	if err != nil {
		return nil, err
	}
	zw.Write(plain)
	if err := zw.Close(); err != nil {
		return nil, err
	}
	gcm, err := gcmOf(key)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	out := append(append([]byte{}, sealMagic...), nonce...)
	return gcm.Seal(out, nonce, z.Bytes(), []byte(aad)), nil
}

// OpenBatch checks and opens a sealed batch; it is at most max bytes once opened.
func OpenBatch(key []byte, aad string, sealed []byte, max int64) ([]byte, error) {
	gcm, err := gcmOf(key)
	if err != nil {
		return nil, err
	}
	n := len(sealMagic) + gcm.NonceSize()
	if len(sealed) < n || !bytes.Equal(sealed[:len(sealMagic)], sealMagic) {
		return nil, errors.New("wlog: not a sealed batch")
	}
	z, err := gcm.Open(nil, sealed[len(sealMagic):n], sealed[n:], []byte(aad))
	if err != nil {
		return nil, errors.New("wlog: the batch doesn't open with this VPS's key, or was changed or moved")
	}
	out, err := io.ReadAll(io.LimitReader(flate.NewReader(bytes.NewReader(z)), max+1))
	if err != nil {
		return nil, fmt.Errorf("wlog: %v", err)
	}
	if int64(len(out)) > max {
		return nil, errors.New("wlog: the batch is larger than allowed")
	}
	return out, nil
}

func gcmOf(key []byte) (cipher.AEAD, error) {
	if len(key) != 32 {
		return nil, errors.New("wlog: the key is 32 bytes")
	}
	b, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(b)
}
