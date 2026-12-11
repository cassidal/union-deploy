// Package transport carries bounded RPC envelopes over the system OpenSSH client.
package transport

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
	"uniondeploy/internal/spec"

	"uniondeploy/internal/api"
	"uniondeploy/internal/inventory"
	"uniondeploy/internal/process"
)

var ErrAgentNotInstalled = errors.New("agent executable is absent on VPS")

func Arguments(host inventory.Host) ([]string, error) {
	if err := host.Validate(); err != nil {
		return nil, err
	}
	return []string{"-F", "/dev/null", "-T", "-a", "-x",
		"-oBatchMode=yes", "-oStrictHostKeyChecking=yes",
		`-oUserKnownHostsFile="` + host.KnownHostsFile + `"`, "-oGlobalKnownHostsFile=/dev/null",
		"-oUpdateHostKeys=no", "-oIdentitiesOnly=yes", "-oPasswordAuthentication=no", "-oKbdInteractiveAuthentication=no",
		"-oForwardAgent=no", "-oClearAllForwardings=yes", "-oConnectTimeout=5", "-oServerAliveInterval=5", "-oServerAliveCountMax=2",
		"-i", host.IdentityFile, "-p", strconv.Itoa(int(host.Port)), "-l", host.User, "--", host.Address,
		// ssh joins remote argv into a shell command: this string must stay constant.
		"/usr/local/bin/union-agent rpc"}, nil
}

func Call(ctx context.Context, host inventory.Host, request api.Request) (api.Response, error) {
	args, err := Arguments(host)
	if err != nil {
		return api.Response{}, err
	}
	input, err := api.EncodeRequest(request)
	if err != nil {
		return api.Response{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	manager := process.New(200 * time.Millisecond)
	var environment []string
	if socket := os.Getenv("SSH_AUTH_SOCK"); socket != "" {
		environment = append(environment, "SSH_AUTH_SOCK="+socket)
	}
	command := process.Command{Executable: "/usr/bin/ssh", Args: args, Input: input, Environment: environment, OutputLimit: 1 << 20}
	result, err := manager.RunCommand(ctx, command)
	if err != nil {
		// A missing RPC command normally exits 127. Confirm the file is absent:
		// the service may also be installed but stopped, broken, or inaccessible.
		var exit *exec.ExitError
		if request.Method == api.Status && errors.As(err, &exit) && exit.ExitCode() == 127 {
			command.Args[len(args)-1] = "test -x /usr/local/bin && test ! -e /usr/local/bin/union-agent && test ! -L /usr/local/bin/union-agent && printf 'absent'"
			command.Input = nil
			check, checkErr := manager.RunCommand(ctx, command)
			if checkErr == nil && string(check.Stdout) == "absent" {
				return api.Response{}, ErrAgentNotInstalled
			}
		}
		// Only classify diagnostics; never print arbitrary SSH/server stderr.
		diagnostic := string(result.Stderr)
		if strings.Contains(diagnostic, "Host key verification failed") || strings.Contains(diagnostic, "REMOTE HOST IDENTIFICATION HAS CHANGED") {
			return api.Response{}, errors.New("SSH host key verification failed; verify the server fingerprint and known_hosts file")
		}
		if strings.Contains(diagnostic, "Permission denied") {
			return api.Response{}, errors.New("SSH authentication failed")
		}
		return api.Response{}, errors.New("SSH request failed; apply outcome may be unknown; retry with the same requestID")
	}
	if result.Truncated {
		return api.Response{}, errors.New("SSH response exceeds size limit")
	}
	return api.DecodeResponse(bytes.NewReader(result.Stdout), request)
}

func StageVault(ctx context.Context, host inventory.Host, id string, input io.Reader) (string, error) {
	args, err := Arguments(host)
	if err != nil || spec.ValidateID(id) != nil {
		return "", errors.New("vault_import_invalid")
	}
	// ValidateID restricts this argument to lowercase ASCII letters, digits and internal hyphens.
	args[len(args)-1] = "/usr/local/bin/union-agent stage-vault " + id
	cmd := process.Command{Executable: "/usr/bin/ssh", Args: args, Stdin: input, OutputLimit: 256}
	if socket := os.Getenv("SSH_AUTH_SOCK"); socket != "" {
		cmd.Environment = []string{"SSH_AUTH_SOCK=" + socket}
	}
	result, err := process.New(200*time.Millisecond).RunCommand(ctx, cmd)
	if err != nil {
		code := strings.TrimSpace(string(result.Stderr))
		switch code {
		case "vault_import_invalid", "vault_import_database", "vault_import_space":
			return "", errors.New(code)
		}
		return "", errors.New("vault_import_failed")
	}
	digest := strings.TrimSpace(string(result.Stdout))
	if result.Truncated || !spec.ValidSHA256(digest) {
		return "", errors.New("vault_import_failed")
	}
	return digest, nil
}
