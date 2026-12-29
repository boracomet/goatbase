package storage

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"crypto/rand"
	"encoding/base64"
	"os"
	"strconv"
	"strings"
)

// The size of a multipart upload is kept beside an encrypted copy, so that a
// caller with access to the table cannot lift the limit. The format is that
// of CryptoJS AES with a passphrase ("Salted__", MD5 key derivation).

func progressCipher(salt []byte) (cipher.Block, []byte) {
	pass := os.Getenv("AUTH_ENCRYPTION_KEY")
	if pass == "" {
		pass = os.Getenv("ENCRYPTION_KEY")
	}
	var key, prev []byte
	for len(key) < 48 {
		sum := md5.Sum(append(append(prev, pass...), salt...))
		prev = sum[:]
		key = append(key, prev...)
	}
	block, _ := aes.NewCipher(key[:32]) // the length is always right
	return block, key[32:48]
}

func signProgress(n int64) (string, error) {
	salt := make([]byte, 8)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	plain := []byte("progress:" + strconv.FormatInt(n, 10))
	pad := aes.BlockSize - len(plain)%aes.BlockSize
	plain = append(plain, bytes.Repeat([]byte{byte(pad)}, pad)...)
	block, iv := progressCipher(salt)
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(plain, plain)
	return base64.StdEncoding.EncodeToString(append(append([]byte("Salted__"), salt...), plain...)), nil
}

func readProgress(s string) (int64, bool) {
	raw, err := base64.StdEncoding.DecodeString(s)
	if err != nil || len(raw) < 32 || len(raw)%aes.BlockSize != 0 {
		return 0, false
	}
	block, iv := progressCipher(raw[8:16])
	b := raw[16:]
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(b, b)
	pad := int(b[len(b)-1])
	if pad < 1 || pad > aes.BlockSize {
		return 0, false
	}
	v, ok := strings.CutPrefix(string(b[:len(b)-pad]), "progress:")
	n, err := strconv.ParseInt(v, 10, 64)
	return n, ok && err == nil
}

// txDetached runs as service_role even when the client has gone.
func (q *request) txDetached(fn func(*dbtx) error) error {
	return q.txCtx(context.WithoutCancel(q.r.Context()), q.s.super, fn)
}
