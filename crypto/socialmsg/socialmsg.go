// Package socialmsg opens the message key of an idena.social private message in the format of contract v7 (the
// website's messageFormat.ts, version byte 1), so the reader's private key never leaves the node:
//
//	[version 1][kind: 1 private, 2 clear][throwaway public key, 33][participant count, 1]
//	[clear kind only: count x participant address, 20]
//	count x ([private kind only: view tag, 2][wrapped message key, 48])
//	[key commitment, 32][nonce, 12][encrypted body]
//
// Each entry's wrapping key and view tag are HKDF-SHA256 of the ECDH secret (the compressed shared point) between the
// throwaway key and the participant's compressed key. The body itself is opened by the app with the message key.
package socialmsg

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdsa"
	"crypto/hkdf"
	"crypto/sha256"
	"errors"
	"math/big"

	"github.com/idena-network/idena-go/common"
	"github.com/idena-network/idena-go/crypto"
)

const (
	Version         = 1
	KindPrivate     = 1
	KindClear       = 2
	MaxParticipants = 100

	publicKeyBytes  = 33
	addressBytes    = 20
	viewTagBytes    = 2
	messageKeyBytes = 32
	wrappedKeyBytes = messageKeyBytes + 16
	commitmentBytes = 32
	nonceBytes      = 12
	// The body's 16 bytes of authentication tag, then at least its braces.
	minCiphertext = 18
)

// ErrNotForReader: the content is not a private or clear message of this format, or no entry of it opens for the key.
var ErrNotForReader = errors.New("not a message for this key")

type header struct {
	kind         byte
	throwawayKey []byte
	count        int
	participants []common.Address
	tags         [][]byte
	wrappedKeys  [][]byte
	commitment   []byte
}

func readHeader(content []byte) (*header, bool) {
	if len(content) < 2 || content[0] != Version || (content[1] != KindPrivate && content[1] != KindClear) {
		return nil, false
	}
	h := &header{kind: content[1]}
	offset := 2
	take := func(n int) []byte {
		if offset+n > len(content) {
			return nil
		}
		part := content[offset : offset+n]
		offset += n
		return part
	}
	if h.throwawayKey = take(publicKeyBytes); h.throwawayKey == nil {
		return nil, false
	}
	count := take(1)
	if count == nil || count[0] < 2 || count[0] > MaxParticipants {
		return nil, false
	}
	h.count = int(count[0])
	if h.kind == KindClear {
		for i := 0; i < h.count; i++ {
			raw := take(addressBytes)
			if raw == nil {
				return nil, false
			}
			h.participants = append(h.participants, common.BytesToAddress(raw))
		}
	}
	for i := 0; i < h.count; i++ {
		if h.kind == KindPrivate {
			tag := take(viewTagBytes)
			if tag == nil {
				return nil, false
			}
			h.tags = append(h.tags, tag)
		}
		wrapped := take(wrappedKeyBytes)
		if wrapped == nil {
			return nil, false
		}
		h.wrappedKeys = append(h.wrappedKeys, wrapped)
	}
	if h.commitment = take(commitmentBytes); h.commitment == nil {
		return nil, false
	}
	if take(nonceBytes) == nil || len(content)-offset < minCiphertext {
		return nil, false
	}
	return h, true
}

func label(name string, parts ...[]byte) string {
	info := []byte("idena.social message v1 " + name)
	for _, part := range parts {
		info = append(info, part...)
	}
	return string(info)
}

func derive(secret []byte, info string, n int) []byte {
	key, err := hkdf.Key(sha256.New, secret, nil, info, n)
	if err != nil {
		panic(err) // only for a length above 255 hash sizes
	}
	return key
}

// sharedPoint is priv * pub as a compressed point, as noble's getSharedSecret(…, true) gives it.
func sharedPoint(priv *ecdsa.PrivateKey, compressed []byte) ([]byte, bool) {
	pub, err := crypto.DecompressPubkey(compressed)
	if err != nil {
		return nil, false
	}
	curve := crypto.S256()
	x, y := curve.ScalarMult(pub.X, pub.Y, priv.D.FillBytes(make([]byte, 32)))
	if x == nil || (x.Sign() == 0 && y.Sign() == 0) {
		return nil, false
	}
	return crypto.CompressPubkey(&ecdsa.PublicKey{Curve: curve, X: new(big.Int).Set(x), Y: new(big.Int).Set(y)}), true
}

func unwrap(key, wrapped []byte) ([]byte, bool) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, false
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, false
	}
	plain, err := gcm.Open(nil, make([]byte, nonceBytes), wrapped, nil)
	return plain, err == nil
}

// OpenKey returns the message key of content for priv (read as the participant at its address) and the entries it
// opened (from 0), after checking the key commitment. The app checks the rest (the body, its participants against these entries).
func OpenKey(priv *ecdsa.PrivateKey, content []byte) (messageKey []byte, entries []int, err error) {
	h, ok := readHeader(content)
	if !ok {
		return nil, nil, ErrNotForReader
	}
	reader := crypto.PubkeyToAddress(priv.PublicKey)
	var candidates []int
	if h.kind == KindClear {
		for i, participant := range h.participants {
			if participant == reader {
				candidates = append(candidates, i)
			}
		}
		if len(candidates) == 0 {
			return nil, nil, ErrNotForReader
		}
	}
	secret, ok := sharedPoint(priv, h.throwawayKey)
	if !ok {
		return nil, nil, ErrNotForReader
	}
	readerKey := crypto.CompressPubkey(&priv.PublicKey)
	if h.kind == KindPrivate {
		tag := derive(secret, label("view tag", h.throwawayKey, readerKey), viewTagBytes)
		for i, entryTag := range h.tags {
			if bytes.Equal(entryTag, tag) {
				candidates = append(candidates, i)
			}
		}
	}
	for _, i := range candidates {
		wrapKey := derive(secret, label("wrapping key", h.throwawayKey, readerKey, []byte{byte(i)}), messageKeyBytes)
		key, ok := unwrap(wrapKey, h.wrappedKeys[i])
		if !ok {
			continue
		}
		// Two entries opening to different keys for one reader: not a message every participant reads the same.
		if messageKey != nil && !bytes.Equal(messageKey, key) {
			return nil, nil, ErrNotForReader
		}
		messageKey = key
		entries = append(entries, i)
	}
	if messageKey == nil || !bytes.Equal(derive(messageKey, label("key commitment"), commitmentBytes), h.commitment) {
		return nil, nil, ErrNotForReader
	}
	return messageKey, entries, nil
}
