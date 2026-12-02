package cloud189

import (
	"bytes"
	"crypto/aes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"regexp"
	"strings"
	"time"
)

func timestamp() int64 { return time.Now().UTC().UnixNano() / 1e6 }

func formatDate(t time.Time) string {
	return t.Format("2006-01-0215:04:05.000")
}

func clientSuffix() map[string]string {
	return map[string]string{
		"clientType": PC,
		"version":    Version,
		"channelId":  ChannelID,
		"rand":       fmt.Sprintf("%d_%d", timestamp()%100000, timestamp()%10000000000),
	}
}

var requestPathRE = regexp.MustCompile(`://[^/]+((/[^/\s?#]+)*)`)

func signatureOfHmac(sessionSecret, sessionKey, operate, fullURL, dateGMT, param string) string {
	m := requestPathRE.FindStringSubmatch(fullURL)
	urlpath := ""
	if len(m) > 1 {
		urlpath = m[1]
	}
	mac := hmac.New(sha1.New, []byte(sessionSecret))
	data := fmt.Sprintf("SessionKey=%s&Operate=%s&RequestURI=%s&Date=%s", sessionKey, operate, urlpath, dateGMT)
	if param != "" {
		data += fmt.Sprintf("&params=%s", param)
	}
	mac.Write([]byte(data))
	return strings.ToUpper(hex.EncodeToString(mac.Sum(nil)))
}

func rsaEncrypt(publicKey, origData string) string {
	block, _ := pem.Decode([]byte(publicKey))
	if block == nil {
		return ""
	}
	pub, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return ""
	}
	rsaPub, ok := pub.(*rsa.PublicKey)
	if !ok {
		return ""
	}
	data, err := rsa.EncryptPKCS1v15(rand.Reader, rsaPub, []byte(origData))
	if err != nil {
		return ""
	}
	return strings.ToUpper(hex.EncodeToString(data))
}

func pkcs7Padding(data []byte, blockSize int) []byte {
	padding := blockSize - len(data)%blockSize
	return append(data, bytes.Repeat([]byte{byte(padding)}, padding)...)
}

func aesECBEncrypt(data, key string) string {
	if len(key) < 16 {
		return ""
	}
	block, err := aes.NewCipher([]byte(key[:16]))
	if err != nil {
		return ""
	}
	padded := pkcs7Padding([]byte(data), block.BlockSize())
	out := make([]byte, len(padded))
	for i := 0; i < len(padded); i += block.BlockSize() {
		block.Encrypt(out[i:i+block.BlockSize()], padded[i:i+block.BlockSize()])
	}
	return strings.ToUpper(hex.EncodeToString(out))
}
