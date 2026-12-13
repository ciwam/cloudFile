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
	"os"
	"path/filepath"

	"github.com/egoist/mygo"

	"github.com/wangs/cloudFile/cache"
)

// meta 表键前缀，凭据专用
const (
	keyServer   = "cred.server"
	keyUsername = "cred.username"
	keyPassword = "cred.password"
	keyName     = "cred.name"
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
// 开发模式（CLOUDFILE_KEY_FILE=1）改存本地文件：dev watch 每次重编译
// 二进制变化，Keychain ACL 按二进制身份放行，会每次弹"允许访问"授权框
// 打断启动；文件密钥与缓存库同目录（0600），生产 .app 仍走 Keychain。
//
// 只在确认"没有密钥"（ErrSecretNotFound）时才生成新密钥。读取被拒绝、
// 存储不可用等错误必须原样返回——静默换新密钥会让所有旧密文永久无法
// 解密（数据级丢失），调用方据此给用户恢复入口。
func loadOrCreateKey() ([]byte, error) {
	if os.Getenv("CLOUDFILE_KEY_FILE") == "1" {
		return loadOrCreateKeyFile()
	}
	b, err := mygo.Secrets.Get(secretKey)
	switch {
	case err == nil && len(b) == 32:
		return b, nil
	case err == nil:
		// 存量密钥长度异常：不覆盖，报告出来让用户决策
		return nil, fmt.Errorf("系统存储中的密钥长度异常（%d 字节，应为 32），不覆盖以免旧数据无法解密", len(b))
	case errors.Is(err, mygo.ErrSecretNotFound):
		// 真没有：生成新密钥
	default:
		return nil, fmt.Errorf("读取系统密钥失败: %w", err)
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

// keyFilePath 文件密钥路径（与缓存库同目录）。
func keyFilePath() (string, error) {
	dir, err := os.UserCacheDir()
	if err != nil {
		dir = os.TempDir()
	}
	p := filepath.Join(dir, "cloudFile")
	if err := os.MkdirAll(p, 0o700); err != nil {
		p = os.TempDir()
	}
	return filepath.Join(p, "key.bin"), nil
}

// KeyFilePath 文件模式（CLOUDFILE_KEY_FILE=1）密钥路径，重置流程用。
func KeyFilePath() (string, error) { return keyFilePath() }

// DeleteSystemKey 删除系统存储中的主密钥（重置流程用；文件模式不适用）。
func DeleteSystemKey() error {
	return mygo.Secrets.Delete(secretKey)
}

// loadOrCreateKeyFile 文件密钥：没有则先试从 Keychain 迁移（可能弹一次
// 授权框），再不行生成新密钥写入文件。密钥文件存在但损坏（长度不对）
// 时报错而非轮换——换新钥会让旧密文全部无法解密。
func loadOrCreateKeyFile() ([]byte, error) {
	path, err := keyFilePath()
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(path)
	switch {
	case err == nil && len(b) == 32:
		return b, nil
	case err == nil:
		return nil, fmt.Errorf("密钥文件损坏（%d 字节，应为 32）: %s，请走重置流程", len(b), path)
	case !os.IsNotExist(err):
		return nil, fmt.Errorf("读取密钥文件失败: %w", err)
	}
	// 文件不存在：先试 Keychain 里的（迁移，不再依赖它）
	if b, err := mygo.Secrets.Get(secretKey); err == nil && len(b) == 32 {
		if err := os.WriteFile(path, b, 0o600); err != nil {
			return nil, err
		}
		return b, nil
	}
	key := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, key); err != nil {
		return nil, err
	}
	if err := os.WriteFile(path, key, 0o600); err != nil {
		return nil, err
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

// Save 保存凭据（各自独立加密）。name 为云端栏显示名，可空。
func (s *Store) Save(server, username, password, name string) error {
	if err := s.put(keyServer, server); err != nil {
		return err
	}
	if err := s.put(keyUsername, username); err != nil {
		return err
	}
	if err := s.put(keyPassword, password); err != nil {
		return err
	}
	return s.put(keyName, name)
}

// Creds 读出的凭据。
type Creds struct {
	Server   string
	Username string
	Password string
	Name     string // 云端栏显示名（网盘品牌名），空则 UI 用默认
}

// Load 读取凭据；从未保存过返回零值（不算错误）。
func (s *Store) Load() (Creds, error) {
	var c Creds
	var err error
	if c.Server, err = s.get(keyServer); err != nil {
		return c, err
	}
	if c.Username, err = s.get(keyUsername); err != nil {
		return c, err
	}
	if c.Password, err = s.get(keyPassword); err != nil {
		return c, err
	}
	c.Name, err = s.get(keyName)
	return c, err
}
