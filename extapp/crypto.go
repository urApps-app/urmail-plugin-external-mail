package extapp

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
)

const (
	kvCredKey     = "sys:cred_key"
	credEncPrefix = "enc:v1:"
)

func decryptSecretWithKey(key []byte, stored string) (string, error) {
	if stored == "" || !strings.HasPrefix(stored, credEncPrefix) {
		return stored, nil
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(stored, credEncPrefix))
	if err != nil {
		return "", fmt.Errorf("decode encrypted credential: %w", err)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	ns := gcm.NonceSize()
	if len(raw) < ns {
		return "", errors.New("encrypted credential too short")
	}
	pt, err := gcm.Open(nil, raw[:ns], raw[ns:], nil)
	if err != nil {
		return "", fmt.Errorf("decrypt credential: %w", err)
	}
	return string(pt), nil
}

func decryptAccountCredentials(ctx context.Context, platform Platform, acct *LinkedAccount) error {
	needsKey := strings.HasPrefix(acct.Password, credEncPrefix) ||
		strings.HasPrefix(acct.AccessToken, credEncPrefix) ||
		strings.HasPrefix(acct.RefreshToken, credEncPrefix)
	if !needsKey {
		return nil
	}
	key, ok, err := platform.KVGet(ctx, kvCredKey)
	if err != nil {
		return fmt.Errorf("load credential key: %w", err)
	}
	if !ok || len(key) != 32 {
		return errors.New("credential encryption key missing or invalid")
	}
	if acct.Password, err = decryptSecretWithKey(key, acct.Password); err != nil {
		return err
	}
	if acct.AccessToken, err = decryptSecretWithKey(key, acct.AccessToken); err != nil {
		return err
	}
	if acct.RefreshToken, err = decryptSecretWithKey(key, acct.RefreshToken); err != nil {
		return err
	}
	return nil
}
