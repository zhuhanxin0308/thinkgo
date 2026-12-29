package release

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
)

func TestVerifySelectedProgram(t *testing.T) {
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(KeyEnv, base64.StdEncoding.EncodeToString(pub))
	root := t.TempDir()
	for _, slot := range []string{"current", "previous"} {
		from := filepath.Join(root, slot, Filename())
		data := []byte(slot)
		if err := os.MkdirAll(filepath.Dir(from), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(from, data, 0700); err != nil {
			t.Fatal(err)
		}
		if _, err := Stage(root, slot, t.TempDir()); err == nil {
			t.Fatal("缺少签名仍可运行")
		}
		digest := sha256.Sum256(data)
		if got, e := Digest(from); e != nil || got != hex.EncodeToString(digest[:]) {
			t.Fatal("启动摘要不一致", e)
		}
		if err := os.WriteFile(from+".sig", []byte("incomplete"), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := Stage(root, slot, t.TempDir()); err == nil {
			t.Fatal("接受了不完整签名")
		}
		if err := os.WriteFile(from+".sig", ed25519.Sign(key, digest[:]), 0600); err != nil {
			t.Fatal(err)
		}
		if e := Verify(root, slot, hex.EncodeToString(digest[:])); e != nil {
			t.Fatal(e)
		}
		if e := Verify(root, slot, "bad"); e == nil {
			t.Fatal("未拒绝错误的在运行程序摘要")
		}
		dir := t.TempDir()
		path, err := Stage(root, slot, dir)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := Stage(root, slot, dir); err == nil {
			t.Fatal("覆盖了在用的程序")
		}
		if err := os.WriteFile(from, []byte("changed"), 0700); err != nil {
			t.Fatal(err)
		}
		if got, err := os.ReadFile(path); err != nil || string(got) != slot {
			t.Fatal("候选内容被替换", err)
		}
		if _, err := Stage(root, slot, t.TempDir()); err == nil {
			t.Fatal("损坏制品仍可执行")
		}
	}
	t.Setenv(KeyEnv, "")
	if _, err := Digest(filepath.Join(root, "missing")); err == nil {
		t.Fatal("接受了已被清除的制品")
	}
	if _, err := Stage(root, "current", t.TempDir()); err == nil {
		t.Fatal("无公钥时未拒绝")
	}
	if _, err := Stage(root, "../", t.TempDir()); err == nil {
		t.Fatal("非法版本目录")
	}
}

// 部署方可以切换整个版本目录，程序本身不得从目录之外的软链接读入。
func TestSignedInputBoundToVersionDirectory(t *testing.T) {
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(KeyEnv, base64.StdEncoding.EncodeToString(pub))
	base := t.TempDir()
	slot := filepath.Join(base, Current)
	if err = os.Mkdir(slot, 0700); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(base, "outside")
	data := []byte("signed")
	if err = os.WriteFile(other, data, 0600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(slot, Filename())
	if err = os.Symlink(other, path); err != nil {
		t.Skipf("无法创建临时软链接 %v", err)
	}
	hash := sha256.Sum256(data)
	if err = os.WriteFile(path+".sig", ed25519.Sign(key, hash[:]), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = Stage(base, Current, t.TempDir()); err == nil {
		t.Fatal("程序文件指向其他目录")
	}
}
