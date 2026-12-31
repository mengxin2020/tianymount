package cloud189

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"math/big"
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

// pkcs7Unpad 去除 PKCS#7 填充
func pkcs7Unpad(data []byte, blockSize int) ([]byte, error) {
	if len(data) == 0 || len(data)%blockSize != 0 {
		return nil, fmt.Errorf("invalid padded data length %d", len(data))
	}
	pad := int(data[len(data)-1])
	if pad == 0 || pad > blockSize || pad > len(data) {
		return nil, fmt.Errorf("invalid padding size %d", pad)
	}
	for _, b := range data[len(data)-pad:] {
		if int(b) != pad {
			return nil, fmt.Errorf("invalid padding byte")
		}
	}
	return data[:len(data)-pad], nil
}

// aesCBCEncryptHex AES-CBC 加密（PKCS#7 填充），返回大写十六进制
func aesCBCEncryptHex(plain, key, iv []byte) (string, error) {
	if len(key) != 16 || len(iv) != 16 {
		return "", fmt.Errorf("AES-128 需要 16 字节密钥")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	padded := pkcs7Padding(plain, block.BlockSize())
	out := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(out, padded)
	return strings.ToUpper(hex.EncodeToString(out)), nil
}

// aesCBCDecryptHex 解密大写十六进制的 AES-CBC 密文（PKCS#7 填充）
func aesCBCDecryptHex(cipherHex string, key, iv []byte) ([]byte, error) {
	if len(key) != 16 || len(iv) != 16 {
		return nil, fmt.Errorf("AES-128 需要 16 字节密钥")
	}
	raw, err := hex.DecodeString(strings.TrimSpace(cipherHex))
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 || len(raw)%aes.BlockSize != 0 {
		return nil, fmt.Errorf("invalid cipher length %d", len(raw))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	out := make([]byte, len(raw))
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(out, raw)
	return pkcs7Unpad(out, block.BlockSize())
}

// rsaEncryptRaw 用 base64 DER 编码的 PKIX 公钥加密，返回大写十六进制。
// 与 rsaEncrypt 的区别：公钥不带 PEM 头（滑块验证码服务直接下发裸公钥）。
func rsaEncryptRaw(pubKeyBase64, origData string) string {
	der, err := base64.StdEncoding.DecodeString(pubKeyBase64)
	if err != nil {
		return ""
	}
	pub, err := x509.ParsePKIXPublicKey(der)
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

const alnumCharset = "abcdefghijklmnopqrstuvwxyz0123456789"

// randomAlnum 生成指定长度的随机小写字母数字串（滑块验证码 reqId 等用途）
func randomAlnum(n int) string {
	b := make([]byte, n)
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		for i := range b {
			b[i] = alnumCharset[time.Now().UnixNano()%int64(len(alnumCharset))]
		}
		return string(b)
	}
	for i := range b {
		b[i] = alnumCharset[buf[i]%byte(len(alnumCharset))]
	}
	return string(b)
}

// randomInt 返回 [0, max) 的随机整数
func randomInt(max int) int {
	if max <= 0 {
		return 0
	}
	n, err := rand.Int(rand.Reader, big.NewInt(int64(max)))
	if err != nil {
		return int(time.Now().UnixNano() % int64(max))
	}
	return int(n.Int64())
}
