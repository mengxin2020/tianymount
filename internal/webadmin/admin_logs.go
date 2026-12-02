package webadmin

import (
	_ "embed"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
)

func (a *Admin) apiLogs(w http.ResponseWriter, r *http.Request) {
	n := 200
	if v := r.URL.Query().Get("lines"); v != "" {
		if x, err := strconv.Atoi(v); err == nil && x > 0 && x <= 2000 {
			n = x
		}
	}
	lines, err := tailFile(a.logFile, n)
	if err != nil {
		respondErr(w, http.StatusNotFound, fmt.Errorf("读取日志失败: %w", err))
		return
	}
	respondOK(w, map[string]interface{}{"file": a.logFile, "lines": lines})
}

// apiLogsClear 清空日志文件（应用以 O_APPEND 方式写日志，截断是安全的）
func (a *Admin) apiLogsClear(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		respondErr(w, http.StatusMethodNotAllowed, errors.New("method not allowed"))
		return
	}
	if a.logFile == "" {
		respondErr(w, http.StatusBadRequest, errors.New("未配置日志文件"))
		return
	}
	f, err := os.OpenFile(a.logFile, os.O_WRONLY|os.O_TRUNC, 0644)
	if err != nil {
		respondErr(w, http.StatusInternalServerError, fmt.Errorf("清空日志失败: %w", err))
		return
	}
	_ = f.Close()
	fmt.Fprintln(os.Stderr, "[admin] 日志已清空")
	respondOK(w, map[string]interface{}{"msg": "日志已清空"})
}

func tailFile(p string, n int) ([]string, error) {
	if p == "" {
		return []string{}, nil
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	const maxRead = 512 * 1024
	start := st.Size() - maxRead
	if start < 0 {
		start = 0
	}
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return nil, err
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, err
	}
	text := string(data)
	if start > 0 {
		if i := strings.IndexByte(text, '\n'); i >= 0 {
			text = text[i+1:]
		}
	}
	text = strings.TrimRight(text, "\n")
	if text == "" {
		return []string{}, nil
	}
	all := strings.Split(text, "\n")
	if len(all) > n {
		all = all[len(all)-n:]
	}
	return all, nil
}
