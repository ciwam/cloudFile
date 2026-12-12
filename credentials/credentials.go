// Package credentials 管理云端连接凭据（服务器地址、账号、密码）：
// 密文用 AES-256-GCM 加密后存本地 SQLite（cache.Store 的 meta 表），
// 加密密钥存各平台系统级存储（macOS Keychain；Windows 移植时换 DPAPI）。
// 密钥与密文分离：拿到 db 文件而拿不到系统存储仍无法解密。
package credentials

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"

	"github.com/egoist/mygo"

	"github.com/wangs/cloudFile/cache"
)

// meta 表键前缀，凭据专用
const (
	keyServer   = "cred.server"
	keyUsername = "cred.username"
	keyPassword = "cred.password"
	keySalt     = "cred.salt"
)

// secretKey 是密钥在系统存储里的名字。轮换密钥需同步重加密所有密文，
// 目前不做轮换。
const secretKey = "credentials-master-key"

// Store 凭据存取。
type Store struct {
	cache *cache.Store
	gcm   cipher.AEAD
}

// Open 准备加密密钥（系统存储没有则生成 32 字节随机密钥写入）并返回存取器。
func Open(cs *cache.Store) (*Store, error) {
	key, err := loadOrCreateKey()
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Store{cache: cs, gcm: gcm}, nil
}

// loadOrCreateKey 从系统级存储读密钥，没有则生成并写入。
func loadOrCreateKey() ([]byte, error) {
	if b, err := mygo.Secrets.Get(secretKey); err == nil && len(b) == 32 {
		return b, nil
	}
	key := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, key); err != nil {
		return nil, err
	}
	if err := mygo.Secrets.Set(secretKey, key); err != nil {
		return nil, fmt.Errorf("密钥写入系统存储失败: %w", err)
	}
	return key, nil
}

// encrypt 加密为 base64(nonce||ciphertext)。
func (s *Store) encrypt(plain string) (string, error) {
	nonce := make([]byte, s.gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}
	sealed := s.gcm.Seal(nonce, nonce, []byte(plain), nil)
	return base64.StdEncoding.EncodeToString(sealed), nil
}

// decrypt 解 base64(nonce||ciphertext)。
func (s *Store) decrypt(enc string) (string, error) {
	if enc == "" {
		return "", nil
	}
	raw, err := base64.StdEncoding.DecodeString(enc)
	if err != nil {
		return "", err
	}
	if len(raw) < s.gcm.NonceSize() {
		return "", errors.New("凭据密文过短")
	}
	plain, err := s.gcm.Open(nil, raw[:s.gcm.NonceSize()], raw[s.gcm.NonceSize():], nil)
	if err != nil {
		return "", fmt.Errorf("凭据解密失败（密钥不匹配?）: %w", err)
	}
	return string(plain), nil
}

func (s *Store) put(key, plain string) error {
	enc, err := s.encrypt(plain)
	if err != nil {
		return err
	}
	return s.cache.SetMeta(context.Background(), key, enc)
}

func (s *Store) get(key string) (string, error) {
	enc, err := s.cache.GetMeta(context.Background(), key)
	if err != nil {
		return "", err
	}
	return s.decrypt(enc)
}

// Save 保存三项凭据（各自独立加密）。
func (s *Store) Save(server, username, password string) error {
	if err := s.put(keyServer, server); err != nil {
		return err
	}
	if err := s.put(keyUsername, username); err != nil {
		return err
	}
	return s.put(keyPassword, password)
}

// Creds 读出的凭据。
type Creds struct {
	Server   string
	Username string
	Password string
}

// Load 读取三项凭据；从未保存过返回零值（不算错误）。
func (s *Store) Load() (Creds, error) {
	var c Creds
	var err error
	if c.Server, err = s.get(keyServer); err != nil {
		return c, err
	}
	if c.Username, err = s.get(keyUsername); err != nil {
		return c, err
	}
	c.Password, err = s.get(keyPassword)
	return c, err
}
