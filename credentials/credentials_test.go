// 密钥读取策略的单元测试：文件模式下密钥持久复用、损坏不静默轮换。
// Keychain 路径依赖系统授权，单测覆盖文件分支。
package credentials

import (
	"os"
	"testing"
)

func TestFileKeyStable(t *testing.T) {
	t.Setenv("CLOUDFILE_KEY_FILE", "1")
	// 指到临时目录：keyFilePath 用 UserCacheDir，改 HOME 影响 macOS 缓存目录
	t.Setenv("HOME", t.TempDir())

	k1, err := loadOrCreateKeyFile()
	if err != nil {
		t.Fatal(err)
	}
	if len(k1) != 32 {
		t.Fatalf("密钥应 32 字节, got %d", len(k1))
	}
	k2, err := loadOrCreateKeyFile()
	if err != nil {
		t.Fatal(err)
	}
	for i := range k1 {
		if k1[i] != k2[i] {
			t.Fatal("文件密钥应跨调用稳定")
		}
	}
}

func TestFileKeyCorruptNotSilentlyRotated(t *testing.T) {
	t.Setenv("CLOUDFILE_KEY_FILE", "1")
	t.Setenv("HOME", t.TempDir())

	// 先生成正常密钥
	k1, err := loadOrCreateKeyFile()
	if err != nil {
		t.Fatal(err)
	}
	// 破坏文件（错误长度）
	path, _ := keyFilePath()
	if err := os.WriteFile(path, []byte("corrupted"), 0o600); err != nil {
		t.Fatal(err)
	}
	// 读取失败必须报错（上层据此给恢复入口），绝不静默生成新密钥——
	// 换新钥后旧密文全部无法解密，等于数据丢失
	if _, err := loadOrCreateKeyFile(); err == nil {
		t.Fatal("损坏密钥文件应报错，不得静默轮换")
	}
	_ = k1
}
