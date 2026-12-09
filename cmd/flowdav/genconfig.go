package main

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"golang.org/x/term"

	"github.com/lyafence/flowdav/internal/config"
)

func prompt(label, defaultVal string) string {
	dflt := ""
	if defaultVal != "" {
		dflt = " [" + defaultVal + "]"
	}
	fmt.Fprintf(os.Stderr, "%s%s: ", label, dflt)
	var s string
	n, err := fmt.Scanln(&s)
	if n == 0 || s == "" || (err != nil && !errors.Is(err, io.EOF)) {
		return defaultVal
	}
	return s
}

func promptSecret(label string) string {
	fmt.Fprintf(os.Stderr, "%s: ", label)
	pass, err := term.ReadPassword(int(os.Stdin.Fd()))
	fmt.Fprintln(os.Stderr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error reading %s: %v\n", label, err)
		os.Exit(1)
	}
	return string(pass)
}

func randBytes(n int) []byte {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic("crypto/rand: " + err.Error())
	}
	return b
}

func generateConfig() ([]byte, error) {
	url := prompt("WebDAV URL", "https://webdav.example.com:8080")
	login := prompt("WebDAV login", "username")
	token := promptSecret("WebDAV token")
	return renderConfig(url, login, token)
}

// renderConfig builds the generated config from the AppConfig schema and
// validates it, so -g cannot emit a file the loader would reject.
func renderConfig(url, login, token string) ([]byte, error) {
	cfg := &config.AppConfig{
		ListenAddr: "127.0.0.1:1080",
		WebDAV: &config.WebDAVConfig{
			URL:      url,
			Login:    login,
			Token:    token,
			BasePath: "data_sync",
		},
		EncKey:  base64.StdEncoding.EncodeToString(randBytes(32)),
		HMacKey: base64.StdEncoding.EncodeToString(randBytes(32)),
	}

	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return nil, err
	}
	if _, err := config.ParseAppConfig(data); err != nil {
		return nil, err
	}
	return data, nil
}
