// Package release 只复核部署方选定的二进制。版本指针、签名和历史均由部署方维护。
package release

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
)

const (
	KeyEnv   = "THINKGO_RELEASE_PUBLIC_KEY" // 部署环境固定的应用专属公钥，标准 Base64。
	Current  = "current"                    // 部署方选定的当前目录。
	Previous = "previous"                   // 部署方保留的上一个成功目录。
)

func Filename() string {
	if runtime.GOOS == "windows" {
		return "think-runtime.exe"
	}
	return "think-runtime"
}

func Digest(path string) (string, error) {
	f, err := os.OpenInRoot(filepath.Dir(path), filepath.Base(path))
	if err != nil {
		return "", err
	}
	defer f.Close()
	hash := sha256.New()
	if _, err = io.Copy(hash, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// Verify 用部署环境的固定公钥核对选中的程序，直接运行已编译宿主时同样适用。
func Verify(base, slot, digest string) error {
	if slot != Current && slot != Previous {
		return errors.New("非法发布目录")
	}
	key, err := base64.StdEncoding.DecodeString(os.Getenv(KeyEnv))
	if err != nil || len(key) != ed25519.PublicKeySize {
		return errors.New("生产模式需要应用专属 Ed25519 公钥")
	}
	sig, err := os.OpenInRoot(filepath.Join(base, slot), Filename()+".sig")
	if err != nil {
		return err
	}
	defer sig.Close()
	signature, err := io.ReadAll(io.LimitReader(sig, ed25519.SignatureSize+1))
	if err != nil || len(signature) != ed25519.SignatureSize {
		return errors.New("制品签名格式错误")
	}
	data, err := hex.DecodeString(digest)
	if err != nil || len(data) != sha256.Size || !ed25519.Verify(key, data, signature) {
		return errors.New("程序签名验证失败")
	}
	return nil
}

// Stage 只在私有目录里运行验签后的副本，防止部署切换软链接影响在用程序。
func Stage(base, slot, dir string) (string, error) {
	if slot != Current && slot != Previous {
		return "", errors.New("非法发布目录")
	}
	in, err := os.OpenInRoot(filepath.Join(base, slot), Filename())
	if err != nil {
		return "", err
	}
	defer in.Close()
	dst, err := os.OpenRoot(dir)
	if err != nil {
		return "", err
	}
	defer dst.Close()
	out, err := dst.OpenFile(Filename(), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return "", err
	}
	hash := sha256.New()
	_, err = io.Copy(io.MultiWriter(out, hash), in)
	if err = errors.Join(err, out.Close()); err != nil {
		return "", err
	}
	if err = Verify(base, slot, hex.EncodeToString(hash.Sum(nil))); err != nil {
		return "", err
	}
	// 验签成功才开放所有者的执行权限，组和其他用户均不可访问。
	return filepath.Join(dir, Filename()), dst.Chmod(Filename(), 0700)
}
