package webadmin

import "testing"

func TestAdminUploadLimit(t *testing.T) {
	t.Setenv("TIANYI_MAX_UPLOAD_MB", "7")
	if got, want := adminUploadLimit(), int64(7)<<20; got != want {
		t.Fatalf("limit = %d, want %d", got, want)
	}

	t.Setenv("TIANYI_MAX_UPLOAD_MB", "0")
	if got := adminUploadLimit(); got != 0 {
		t.Fatalf("disabled limit = %d, want 0", got)
	}

	t.Setenv("TIANYI_MAX_UPLOAD_MB", "invalid")
	if got := adminUploadLimit(); got != defaultAdminUploadLimit {
		t.Fatalf("invalid limit = %d, want default %d", got, defaultAdminUploadLimit)
	}
}
