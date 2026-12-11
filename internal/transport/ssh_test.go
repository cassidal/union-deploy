package transport

import (
	"strings"
	"testing"
	"uniondeploy/internal/inventory"
)

func TestSSHArgumentsPinTrustAndRemoteCommand(t *testing.T) {
	h := inventory.Host{Name: "a", Address: "2001:db8::1", User: "root", Port: 2222, IdentityFile: "/tmp/key with spaces", KnownHostsFile: "/tmp/known hosts"}
	args, err := Arguments(h)
	if err != nil {
		t.Fatal(err)
	}
	if args[len(args)-1] != "/usr/local/bin/union-agent rpc" || args[len(args)-2] != h.Address {
		t.Fatal("unfixed remote command")
	}
	joined := strings.Join(args, "\n")
	for _, arg := range []string{"-F\n/dev/null", "-oStrictHostKeyChecking=yes", `-oUserKnownHostsFile="/tmp/known hosts"`, "-oForwardAgent=no", "-oIdentitiesOnly=yes", "-oBatchMode=yes", "-i\n/tmp/key with spaces", "-p\n2222"} {
		if !strings.Contains(joined, arg) {
			t.Errorf("missing SSH constraint %s", arg)
		}
	}
}
