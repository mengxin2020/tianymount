package webadmin

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"strings"
)

func normPath(p string) string {
	p = strings.ReplaceAll(p, "\\", "/")
	p = strings.TrimSpace(p)
	p = strings.Trim(p, "/")
	if p == "" {
		return ""
	}
	clean := path.Clean("/" + p)
	return strings.TrimPrefix(clean, "/")
}

func joinPath(dir, name string) string {
	if dir == "" {
		return name
	}
	return dir + "/" + name
}

func decodeJSON(r *http.Request, v interface{}) error {
	defer r.Body.Close()
	limited := &io.LimitedReader{R: r.Body, N: 1 << 20}
	dec := json.NewDecoder(limited)
	if err := dec.Decode(v); err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		return fmt.Errorf("请求格式错误: %w", err)
	}
	// 拒绝尾部多余内容；若 1MB 限制已耗尽且原 body 仍有数据，说明请求被截断，一并拒绝
	var extra interface{}
	if err := dec.Decode(&extra); err != io.EOF {
		return errors.New("请求格式错误: 存在多余内容")
	}
	if limited.N == 0 {
		var one [1]byte
		if n, _ := r.Body.Read(one[:]); n > 0 {
			return errors.New("请求格式错误: 请求体超过 1MB")
		}
	}
	return nil
}

func writeJSON(w http.ResponseWriter, v interface{}) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(v)
}

func respondOK(w http.ResponseWriter, data interface{}) {
	writeJSON(w, map[string]interface{}{"ok": true, "data": data})
}

func respondErr(w http.ResponseWriter, code int, err error) {
	msg := err.Error()
	if code >= http.StatusInternalServerError {
		// 5xx 不回显内部路径/云 API 细节，只写服务端日志
		fmt.Fprintln(os.Stderr, "[admin] internal error:", msg)
		msg = "服务端错误，请查看日志"
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]interface{}{"ok": false, "error": msg})
}
