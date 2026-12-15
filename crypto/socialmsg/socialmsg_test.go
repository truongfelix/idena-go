package socialmsg

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdsa"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"os"
	"testing"

	"github.com/idena-network/idena-go/common"
	"github.com/idena-network/idena-go/crypto"
	"github.com/stretchr/testify/require"
)

// encode builds a message as the website's encodePrivateMessage does (the body left as random bytes: the node never
// opens it), with entries for the given keys in their order.
func encode(t *testing.T, kind byte, keys []*ecdsa.PublicKey, messageKey []byte) []byte {
	throwaway, err := crypto.GenerateKey()
	require.NoError(t, err)
	throwawayKey := crypto.CompressPubkey(&throwaway.PublicKey)
	content := append([]byte{Version, kind}, throwawayKey...)
	content = append(content, byte(len(keys)))
	if kind == KindClear {
		for _, key := range keys {
			address := crypto.PubkeyToAddress(*key)
			content = append(content, address.Bytes()...)
		}
	}
	for i, key := range keys {
		participantKey := crypto.CompressPubkey(key)
		secret, ok := sharedPoint(throwaway, participantKey)
		require.True(t, ok)
		block, err := aes.NewCipher(derive(secret, label("wrapping key", throwawayKey, participantKey, []byte{byte(i)}), messageKeyBytes))
		require.NoError(t, err)
		gcm, err := cipher.NewGCM(block)
		require.NoError(t, err)
		if kind == KindPrivate {
			content = append(content, derive(secret, label("view tag", throwawayKey, participantKey), viewTagBytes)...)
		}
		content = append(content, gcm.Seal(nil, make([]byte, nonceBytes), messageKey, nil)...)
	}
	content = append(content, derive(messageKey, label("key commitment"), commitmentBytes)...)
	body := make([]byte, nonceBytes+40)
	_, err = rand.Read(body)
	require.NoError(t, err)
	return append(content, body...)
}

func keys(t *testing.T, n int) []*ecdsa.PrivateKey {
	var result []*ecdsa.PrivateKey
	for i := 0; i < n; i++ {
		key, err := crypto.GenerateKey()
		require.NoError(t, err)
		result = append(result, key)
	}
	return result
}

func publicKeys(privs ...*ecdsa.PrivateKey) []*ecdsa.PublicKey {
	var result []*ecdsa.PublicKey
	for _, priv := range privs {
		result = append(result, &priv.PublicKey)
	}
	return result
}

func TestOpenKeyEachParticipantBothKinds(t *testing.T) {
	people := keys(t, 3)
	outsider := keys(t, 1)[0]
	messageKey := make([]byte, messageKeyBytes)
	_, _ = rand.Read(messageKey)
	for _, kind := range []byte{KindPrivate, KindClear} {
		content := encode(t, kind, publicKeys(people...), messageKey)
		for i, person := range people {
			key, entries, err := OpenKey(person, content)
			require.NoError(t, err, "kind %d participant %d", kind, i)
			require.Equal(t, messageKey, key)
			require.Equal(t, []int{i}, entries)
		}
		_, _, err := OpenKey(outsider, content)
		require.ErrorIs(t, err, ErrNotForReader, "kind %d outsider", kind)
	}
}

func TestOpenKeyToSelfOpensBothEntries(t *testing.T) {
	me := keys(t, 1)[0]
	messageKey := make([]byte, messageKeyBytes)
	_, _ = rand.Read(messageKey)
	for _, kind := range []byte{KindPrivate, KindClear} {
		key, entries, err := OpenKey(me, encode(t, kind, publicKeys(me, me), messageKey))
		require.NoError(t, err)
		require.Equal(t, messageKey, key)
		require.Equal(t, []int{0, 1}, entries)
	}
}

func TestOpenKeyRefusesBrokenMessages(t *testing.T) {
	people := keys(t, 2)
	messageKey := make([]byte, messageKeyBytes)
	_, _ = rand.Read(messageKey)
	content := encode(t, KindPrivate, publicKeys(people...), messageKey)
	commitmentAt := 2 + publicKeyBytes + 1 + 2*(viewTagBytes+wrappedKeyBytes)

	cases := map[string]func([]byte) []byte{
		"version 2":         func(c []byte) []byte { c[0] = 2; return c },
		"public kind":       func(c []byte) []byte { c[1] = 0; return c },
		"one participant":   func(c []byte) []byte { c[2+publicKeyBytes] = 1; return c },
		"101 participants":  func(c []byte) []byte { c[2+publicKeyBytes] = 101; return c },
		"truncated header":  func(c []byte) []byte { return c[:commitmentAt+10] },
		"body too short":    func(c []byte) []byte { return c[:commitmentAt+commitmentBytes+nonceBytes+17] },
		"wrong commitment":  func(c []byte) []byte { c[commitmentAt] ^= 1; return c },
		"throwaway changed": func(c []byte) []byte { c[5] ^= 1; return c },
		"empty":             func([]byte) []byte { return nil },
	}
	for name, breakIt := range cases {
		broken := breakIt(append([]byte(nil), content...))
		_, _, err := OpenKey(people[0], broken)
		require.ErrorIs(t, err, ErrNotForReader, name)
	}
}

func TestOpenKeyRefusesTwoKeysForOneReader(t *testing.T) {
	// A message to oneself whose two entries wrap two different message keys.
	me := keys(t, 1)[0]
	other := make([]byte, messageKeyBytes)
	other[0] = 1
	throwaway, err := crypto.GenerateKey()
	require.NoError(t, err)
	throwawayKey := crypto.CompressPubkey(&throwaway.PublicKey)
	readerKey := crypto.CompressPubkey(&me.PublicKey)
	secret, ok := sharedPoint(throwaway, readerKey)
	require.True(t, ok)
	content := append([]byte{Version, KindClear}, throwawayKey...)
	content = append(content, 2)
	address := crypto.PubkeyToAddress(me.PublicKey)
	content = append(content, address.Bytes()...)
	content = append(content, address.Bytes()...)
	for i, messageKey := range [][]byte{make([]byte, messageKeyBytes), other} {
		block, _ := aes.NewCipher(derive(secret, label("wrapping key", throwawayKey, readerKey, []byte{byte(i)}), messageKeyBytes))
		gcm, _ := cipher.NewGCM(block)
		content = append(content, gcm.Seal(nil, make([]byte, nonceBytes), messageKey, nil)...)
	}
	// The commitment matches the last entry's key: only the two-key check can refuse the message.
	content = append(content, derive(other, label("key commitment"), commitmentBytes)...)
	content = append(content, make([]byte, nonceBytes+40)...)
	_, _, err = OpenKey(me, content)
	require.ErrorIs(t, err, ErrNotForReader)
}

// The website's own messages (testdata/website-vectors.json, made by idena.social-ui's messageFormat.ts): each
// participant's key opens the message key the website used.
func TestOpenKeyWebsiteVectors(t *testing.T) {
	raw, err := os.ReadFile("testdata/website-vectors.json")
	require.NoError(t, err)
	var vectors []struct {
		Name       string   `json:"name"`
		Content    string   `json:"content"`
		MessageKey string   `json:"websiteMessageKey"`
		Readers    []string `json:"readers"`
		Entries    [][]int  `json:"entries"`
		Outsider   string   `json:"outsider"`
	}
	require.NoError(t, json.Unmarshal(raw, &vectors))
	require.NotEmpty(t, vectors)
	for _, v := range vectors {
		content := common.FromHex(v.Content)
		for i, readerHex := range v.Readers {
			reader, err := crypto.HexToECDSA(readerHex)
			require.NoError(t, err)
			key, entries, err := OpenKey(reader, content)
			require.NoError(t, err, "%s reader %d", v.Name, i)
			require.Equal(t, v.MessageKey, hex.EncodeToString(key), "%s reader %d", v.Name, i)
			require.Equal(t, v.Entries[i], entries, "%s reader %d", v.Name, i)
		}
		outsider, err := crypto.HexToECDSA(v.Outsider)
		require.NoError(t, err)
		_, _, err = OpenKey(outsider, content)
		require.ErrorIs(t, err, ErrNotForReader, v.Name)
	}
}
