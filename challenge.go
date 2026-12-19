package main

import (
	"crypto/aes"
	"crypto/cipher"
	"encoding/hex"
	"errors"
	"strings"
)

// InfinityFree / MyOwnFreeHost 的 testcookie 防护会返回一段包含如下代码的 HTML 校验页：
//
//	var a=toNumbers("<key>"), b=toNumbers("<iv>"), c=toNumbers("<cipher>");
//	document.cookie="__test="+toHex(slowAES.decrypt(c,2,a,b))+"; max-age=21600; ...";
//	location.href="<target>";
//
// slowAES.decrypt(c, 2, a, b) 等价于 AES-128-CBC 解密（不做去填充），
// 输出 16 字节明文十六进制，即 __test Cookie 的值。
//
// 说明：为了控制 Wasm 体积，这里不使用 regexp 包，改用字符串扫描解析。

type challenge struct {
	keyHex    string
	ivHex     string
	cipherHex string
	cookie    string
	target    string
}

// aesCBCDecryptHex 解密 AES-128-CBC（无填充去除），返回完整明文的小写十六进制。
func aesCBCDecryptHex(keyHex, ivHex, cipherHex string) (string, error) {
	key, err := hex.DecodeString(keyHex)
	if err != nil {
		return "", err
	}
	iv, err := hex.DecodeString(ivHex)
	if err != nil {
		return "", err
	}
	ct, err := hex.DecodeString(cipherHex)
	if err != nil {
		return "", err
	}
	if len(key) != 16 || len(iv) != 16 || len(ct) == 0 || len(ct)%aes.BlockSize != 0 {
		return "", errors.New("invalid AES-128-CBC parameters")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	out := make([]byte, len(ct))
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(out, ct)
	return hex.EncodeToString(out), nil
}

func isIdentChar(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '$'
}

func isHexByte(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

func skipSpaces(s string, i int) int {
	for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r') {
		i++
	}
	return i
}

// findToNumbers 在 HTML 中查找 `<name> = toNumbers("<hex>")` 并返回十六进制字符串。
func findToNumbers(html, name string) (string, bool) {
	for from := 0; from < len(html); {
		idx := strings.Index(html[from:], name)
		if idx < 0 {
			return "", false
		}
		start := from + idx
		from = start + len(name)
		// name 必须是独立标识符（前面不能是字母/数字/下划线）
		if start > 0 && isIdentChar(html[start-1]) {
			continue
		}
		i := skipSpaces(html, from)
		if i >= len(html) || html[i] != '=' {
			continue
		}
		i = skipSpaces(html, i+1)
		const call = "toNumbers("
		if !strings.HasPrefix(html[i:], call) {
			continue
		}
		i = skipSpaces(html, i+len(call))
		if i >= len(html) || (html[i] != '"' && html[i] != '\'') {
			continue
		}
		quote := html[i]
		i++
		hexStart := i
		for i < len(html) && isHexByte(html[i]) {
			i++
		}
		if i == hexStart || i >= len(html) || html[i] != quote {
			continue
		}
		return html[hexStart:i], true
	}
	return "", false
}

// findChallengeTarget 查找 `location.href = "<url>"` 中的跳转地址。
func findChallengeTarget(html string) string {
	const key = "location.href"
	idx := strings.Index(html, key)
	if idx < 0 {
		return ""
	}
	i := skipSpaces(html, idx+len(key))
	if i >= len(html) || html[i] != '=' {
		return ""
	}
	i = skipSpaces(html, i+1)
	if i >= len(html) || (html[i] != '"' && html[i] != '\'') {
		return ""
	}
	quote := html[i]
	i++
	start := i
	for i < len(html) && html[i] != quote && html[i] != '\n' && html[i] != '\r' {
		i++
	}
	if i >= len(html) || html[i] != quote || i == start {
		return ""
	}
	return html[start:i]
}

// detectChallenge 识别校验页并计算出 __test Cookie；非校验页返回 nil。
func detectChallenge(html string) *challenge {
	if !strings.Contains(html, "slowAES") && !strings.Contains(html, "__test=") {
		return nil
	}
	a, okA := findToNumbers(html, "a")
	b, okB := findToNumbers(html, "b")
	c, okC := findToNumbers(html, "c")
	if !okA || !okB || !okC {
		return nil
	}
	cookie, err := aesCBCDecryptHex(a, b, c)
	if err != nil || cookie == "" {
		return nil
	}
	return &challenge{
		keyHex:    a,
		ivHex:     b,
		cipherHex: c,
		cookie:    cookie,
		target:    findChallengeTarget(html),
	}
}
