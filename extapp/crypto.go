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

func getOrCreateCredKey(ctx context.Context, platform Platform) ([]byte, error) {
	if raw, ok, err := platform.KVGet(ctx, kvCredKey); err == nil && ok && len(raw) == 32 {
		return raw, nil
	}
	key := platform.RandomBytes(32)
	if len(key) != 32 {
		return nil, errors.New("failed to generate 32-byte credential encryption key")
	}
	if err := platform.KVPut(ctx, kvCredKey, key, 0); err != nil {
		return nil, fmt.Errorf("store credential key: %w", err)
	}
	return key, nil
}

func encryptSecret(ctx context.Context, platform Platform, key []byte, plaintext string) (string, error) {
	if plaintext == "" || strings.HasPrefix(plaintext, credEncPrefix) {
		return plaintext, nil
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := platform.RandomBytes(gcm.NonceSize())
	if len(nonce) != gcm.NonceSize() {
		return "", errors.New("failed to generate gcm nonce")
	}
	// Format: nonce || ciphertext
	combined := gcm.Seal(append([]byte(nil), nonce...), nonce, []byte(plaintext), nil)
	return credEncPrefix + base64.StdEncoding.EncodeToString(combined), nil
}

func decryptSecret(ctx context.Context, platform Platform, stored string) (string, error) {
	if stored == "" || !strings.HasPrefix(stored, credEncPrefix) {
		return stored, nil
	}
	key, ok, err := platform.KVGet(ctx, kvCredKey)
	if err != nil {
		return "", fmt.Errorf("load credential key: %w", err)
	}
	if !ok || len(key) != 32 {
		return "", errors.New("credential encryption key missing or invalid")
	}
	return decryptSecretWithKey(key, stored)
}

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

func encryptAccountCredentials(ctx context.Context, platform Platform, acct LinkedAccount) (LinkedAccount, error) {
	if acct.Password == "" && acct.AccessToken == "" && acct.RefreshToken == "" {
		return acct, nil
	}
	key, err := getOrCreateCredKey(ctx, platform)
	if err != nil {
		return acct, err
	}
	if acct.Password, err = encryptSecret(ctx, platform, key, acct.Password); err != nil {
		return acct, err
	}
	if acct.AccessToken, err = encryptSecret(ctx, platform, key, acct.AccessToken); err != nil {
		return acct, err
	}
	if acct.RefreshToken, err = encryptSecret(ctx, platform, key, acct.RefreshToken); err != nil {
		return acct, err
	}
	return acct, nil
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
