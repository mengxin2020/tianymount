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
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	if err := dec.Decode(v); err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		return fmt.Errorf("请求格式错误: %w", err)
	}
	// 拒绝尾部多余内容（含超过 1MB 被截断的 body）
	var extra interface{}
	if err := dec.Decode(&extra); err != io.EOF {
		return errors.New("请求格式错误: 存在多余内容")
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
