package agentloop

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sync"
)

// 设了就直接用这个 agentloopd，不解压内嵌的版本（缓存目录只读或不允许执行时用）。
const pathEnv = "AGENTLOOPD_PATH"

func daemonPath() (string, error) {
	if p := os.Getenv(pathEnv); p != "" {
		return p, nil
	}
	return bundledPath()
}

// bundledPath 把内嵌的 agentloopd 解压到缓存目录，目录名带内容哈希，不同版本互不覆盖；每个进程只解压一次。
var bundledPath = sync.OnceValues(func() (string, error) {
	if len(daemonGz) == 0 {
		return "", fmt.Errorf("agentloop: no bundled agentloopd for %s/%s, set %s", runtime.GOOS, runtime.GOARCH, pathEnv)
	}
	// 不退回 os.TempDir()：公共目录里的固定路径可被别的用户预先放置程序
	dir, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("agentloop: %w, set %s", err, pathEnv)
	}
	sum := sha256.Sum256(daemonGz)
	name := "agentloopd"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	path := filepath.Join(dir, "agentloop", hex.EncodeToString(sum[:8]), name)
	if _, err := os.Stat(path); err == nil {
		return path, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", fmt.Errorf("agentloop: %w, or set %s", err, pathEnv)
	}
	tmp, err := unpack(filepath.Dir(path), name)
	if err != nil {
		return "", fmt.Errorf("agentloop: unpack agentloopd: %w, or set %s", err, pathEnv)
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		// 别的进程已经解压好并在运行，Windows 上覆盖会失败
		if _, statErr := os.Stat(path); statErr == nil {
			return path, nil
		}
		return "", fmt.Errorf("agentloop: %w", err)
	}
	return path, nil
})

func unpack(dir, name string) (string, error) {
	zr, err := gzip.NewReader(bytes.NewReader(daemonGz))
	if err != nil {
		return "", err
	}
	f, err := os.CreateTemp(dir, name+".tmp*")
	if err != nil {
		return "", err
	}
	_, err = io.Copy(f, zr)
	err = errors.Join(err, zr.Close(), f.Chmod(0o755), f.Close())
	if err != nil {
		os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}
