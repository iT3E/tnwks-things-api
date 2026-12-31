package main

import (
	"crypto/rand"
	"encoding/base64"
)

// newOrderToken returns an unguessable, URL-safe token for an order's public
// tracking link. 32 bytes of crypto/rand → ~43 chars of base64url. This is the
// capability that lets an anonymous buyer read their order without signing in,
// so it must never be sequential or derived from the order id.
func newOrderToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}
