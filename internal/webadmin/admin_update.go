package webadmin

import (
	"net/http"

	"github.com/tianyi-mount/tianyi-mount/internal/updater"
)

// apiUpdateCheck 查询 GitHub Releases 上的最新版本。
func (a *Admin) apiUpdateCheck(w http.ResponseWriter, r *http.Request) {
	force := r.URL.Query().Get("force") == "1"
	status, err := updater.Check(a.version, force)
	if err != nil {
		respondErr(w, http.StatusBadGateway, err)
		return
	}
	respondOK(w, status)
}

// apiUpdate 下载并替换当前架构的最新二进制。
func (a *Admin) apiUpdate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Version string `json:"version"`
	}
	if err := decodeJSON(r, &req); err != nil {
		respondErr(w, http.StatusBadRequest, err)
		return
	}
	result, err := updater.Apply(req.Version)
	if err != nil {
		respondErr(w, http.StatusBadGateway, err)
		return
	}
	respondOK(w, result)
}
