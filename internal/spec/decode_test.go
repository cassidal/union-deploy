package spec

import "testing"

func TestReservedRepositoryNames(t *testing.T) {
	for _, id := range []string{"config", "data", "index", "keys", "locks", "snapshots"} {
		raw := []byte(`{"apiVersion":"union/v1","kind":"BackupRepository","metadata":{"id":"` + id + `"},"spec":{"listen":"0.0.0.0:8443","quotaBytes":1024,"appendOnly":true,"tlsCertSecret":"cert","tlsKeySecret":"key","htpasswdSecret":"auth"}}`)
		if _, err := DecodeJSON(raw); err == nil {
			t.Fatal("reserved name accepted", id)
		}
	}
}
