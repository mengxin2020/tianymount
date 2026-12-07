package main

import "testing"

func TestWebDAVWriteMethodCoversStateChangingMethods(t *testing.T) {
	writes := []string{"PUT", "DELETE", "MKCOL", "MOVE", "COPY", "PROPPATCH", "POST", "PATCH", "LOCK", "UNLOCK", "MKCALENDAR", "ACL"}
	for _, m := range writes {
		if !webdavWriteMethod(m) {
			t.Errorf("%s should be treated as write method", m)
		}
	}
	reads := []string{"GET", "HEAD", "OPTIONS", "PROPFIND", "REPORT"}
	for _, m := range reads {
		if webdavWriteMethod(m) {
			t.Errorf("%s should not be treated as write method", m)
		}
	}
}
