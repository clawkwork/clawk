package sandbox

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A real ed25519 public key blob (GitHub's published host key) — the
// resolver base64-validates the key, so a placeholder won't do.
const testPubKeyBlob = "AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl"

func fakeGitConfig(kv map[string]string) func(string) string {
	return func(key string) string { return kv[key] + "\n" }
}

// gitConfigGet parses blob with the real git binary, so the assertions
// are about what git in the guest will read, not about our formatting.
func gitConfigGet(t *testing.T, blob []byte, key string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "gitconfig")
	require.NoError(t, os.WriteFile(path, blob, 0o644))
	out, err := exec.Command("git", "config", "--file", path, "--get", key).Output()
	if err != nil {
		return "" // unset
	}
	return strings.TrimSpace(string(out))
}

// Regression guard: a host that signs commits with an ssh key held in
// its agent got unsigned commits in the sandbox, because the synthesized
// guest gitconfig carried only user.name/email.
func TestGuestGitConfigCarriesSSHSigning(t *testing.T) {
	blob := renderGuestGitConfig(fakeGitConfig(map[string]string{
		"user.name":       "Ada",
		"user.email":      "ada@example.com",
		"gpg.format":      "ssh",
		"user.signingkey": "ssh-ed25519 " + testPubKeyBlob,
		"commit.gpgsign":  "true",
	}), true)

	require.Equal(t, "Ada", gitConfigGet(t, blob, "user.name"))
	require.Equal(t, "ada@example.com", gitConfigGet(t, blob, "user.email"))
	require.Equal(t, "ssh", gitConfigGet(t, blob, "gpg.format"))
	require.Equal(t, "key::ssh-ed25519 "+testPubKeyBlob, gitConfigGet(t, blob, "user.signingkey"))
	require.Equal(t, "true", gitConfigGet(t, blob, "commit.gpgsign"))
	require.Empty(t, gitConfigGet(t, blob, "tag.gpgsign"), "tag.gpgsign is mirrored, not invented")
	require.Equal(t, "https://github.com/", gitConfigGet(t, blob, "url.git@github.com:.insteadof"))
}

func TestGuestGitConfigSigningMirrorsTagAndKeyPrefix(t *testing.T) {
	blob := renderGuestGitConfig(fakeGitConfig(map[string]string{
		"gpg.format":      "ssh",
		"user.signingkey": "key::ssh-ed25519 " + testPubKeyBlob + " ada@laptop",
		"tag.gpgsign":     "yes",
	}), true)

	// No name/email on the host: [user] still carries the key.
	require.Equal(t, "key::ssh-ed25519 "+testPubKeyBlob, gitConfigGet(t, blob, "user.signingkey"))
	require.Equal(t, "true", gitConfigGet(t, blob, "tag.gpgsign"))
	require.Empty(t, gitConfigGet(t, blob, "commit.gpgsign"))
}

// The exact bytes, because template whitespace trimming is easy to get
// subtly wrong: sections separated by one blank line, tab-indented keys,
// no leading or trailing blank lines.
func TestGuestGitConfigLayout(t *testing.T) {
	full := renderGuestGitConfig(fakeGitConfig(map[string]string{
		"user.name":       "Ada",
		"user.email":      "ada@example.com",
		"gpg.format":      "ssh",
		"user.signingkey": "ssh-ed25519 " + testPubKeyBlob,
		"commit.gpgsign":  "true",
		"tag.gpgsign":     "true",
	}), true)
	require.Equal(t, "[user]\n\tname = Ada\n\temail = ada@example.com\n\tsigningkey = key::ssh-ed25519 "+testPubKeyBlob+"\n\n"+
		"[gpg]\n\tformat = ssh\n\n"+
		"[commit]\n\tgpgsign = true\n\n"+
		"[tag]\n\tgpgsign = true\n\n"+
		"[url \"git@github.com:\"]\n\tinsteadOf = https://github.com/\n", string(full))

	emailOnly := renderGuestGitConfig(fakeGitConfig(map[string]string{"user.email": "ada@example.com"}), true)
	require.Equal(t, "[user]\n\temail = ada@example.com\n\n"+
		"[url \"git@github.com:\"]\n\tinsteadOf = https://github.com/\n", string(emailOnly))

	// No host identity at all: no empty [user] block.
	bare := renderGuestGitConfig(fakeGitConfig(nil), true)
	require.Equal(t, "[url \"git@github.com:\"]\n\tinsteadOf = https://github.com/\n", string(bare))
}

// A .pub path means the host signs through its agent too, so the key is
// inlined (the host path doesn't exist in the guest). The comment field
// is dropped: it is free text and has no business in a config value.
func TestGuestGitConfigInlinesPubKeyFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	require.NoError(t, os.MkdirAll(filepath.Join(home, ".ssh"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(home, ".ssh", "id_ed25519.pub"),
		[]byte("ssh-ed25519 "+testPubKeyBlob+" ada@laptop # \"x\"\n"), 0o644))

	blob := renderGuestGitConfig(fakeGitConfig(map[string]string{
		"gpg.format":      "ssh",
		"user.signingkey": "~/.ssh/id_ed25519.pub",
		"commit.gpgsign":  "true",
	}), true)

	require.Equal(t, "key::ssh-ed25519 "+testPubKeyBlob, gitConfigGet(t, blob, "user.signingkey"))
	require.Equal(t, "true", gitConfigGet(t, blob, "commit.gpgsign"))
}

// Every case here must leave signing OFF in the guest: turning on
// commit.gpgsign where the guest can't sign makes every commit fail,
// which is worse than an unsigned one.
func TestGuestGitConfigOmitsSigningWhenGuestCannotSign(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	priv := filepath.Join(home, "id_ed25519")
	require.NoError(t, os.WriteFile(priv, []byte("-----BEGIN OPENSSH PRIVATE KEY-----\n"), 0o600))

	literal := "ssh-ed25519 " + testPubKeyBlob
	cases := []struct {
		name      string
		cfg       map[string]string
		forwarded bool
	}{
		{"no agent forwarding", map[string]string{"gpg.format": "ssh", "user.signingkey": literal, "commit.gpgsign": "true"}, false},
		{"openpgp (default format)", map[string]string{"user.signingkey": "ABCD1234", "commit.gpgsign": "true"}, true},
		{"x509", map[string]string{"gpg.format": "x509", "user.signingkey": literal, "commit.gpgsign": "true"}, true},
		{"no signing key", map[string]string{"gpg.format": "ssh", "commit.gpgsign": "true"}, true},
		{"private key path (host signs from disk, agent may not hold it)", map[string]string{"gpg.format": "ssh", "user.signingkey": priv, "commit.gpgsign": "true"}, true},
		{"missing .pub file", map[string]string{"gpg.format": "ssh", "user.signingkey": filepath.Join(home, "nope.pub"), "commit.gpgsign": "true"}, true},
		{"malformed literal", map[string]string{"gpg.format": "ssh", "user.signingkey": "ssh-ed25519 not*base64", "commit.gpgsign": "true"}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			blob := renderGuestGitConfig(fakeGitConfig(tc.cfg), tc.forwarded)
			for _, key := range []string{"gpg.format", "user.signingkey", "commit.gpgsign", "tag.gpgsign"} {
				require.Empty(t, gitConfigGet(t, blob, key), key)
			}
			require.Equal(t, "https://github.com/", gitConfigGet(t, blob, "url.git@github.com:.insteadof"))
		})
	}
}

// End-to-end: the rendered config, a public key, and an agent holding the
// private half are all a guest has — and that must be enough for git to
// produce a signed commit. The private key file is deleted before the
// commit to prove the signature came through the agent.
func TestGuestGitConfigSignsCommitThroughAgent(t *testing.T) {
	for _, bin := range []string{"git", "ssh-agent", "ssh-add", "ssh-keygen"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s not on PATH", bin)
		}
	}
	// Not t.TempDir(): its path can overflow the ~104-byte unix socket limit.
	dir, err := os.MkdirTemp("", "cksign")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	key := filepath.Join(dir, "k")
	out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", "a comment", "-f", key).CombinedOutput()
	require.NoError(t, err, string(out))

	sock := filepath.Join(dir, "a.sock")
	agent := exec.Command("ssh-agent", "-D", "-a", sock)
	agentLog, err := os.Create(filepath.Join(dir, "agent.log"))
	require.NoError(t, err)
	defer agentLog.Close()
	agent.Stdout, agent.Stderr = agentLog, agentLog
	require.NoError(t, agent.Start())
	t.Cleanup(func() { _ = agent.Process.Kill(); _ = agent.Wait() })
	if !assert.Eventually(t, func() bool { _, err := os.Stat(sock); return err == nil },
		5*time.Second, 20*time.Millisecond) {
		logged, _ := os.ReadFile(agentLog.Name())
		t.Fatalf("ssh-agent never bound %s: %s", sock, logged)
	}

	add := exec.Command("ssh-add", key)
	add.Env = append(os.Environ(), "SSH_AUTH_SOCK="+sock)
	out, err = add.CombinedOutput()
	require.NoError(t, err, string(out))

	pub, err := os.ReadFile(key + ".pub")
	require.NoError(t, err)
	require.NoError(t, os.Remove(key))

	home := filepath.Join(dir, "home")
	require.NoError(t, os.MkdirAll(home, 0o755))
	blob := renderGuestGitConfig(fakeGitConfig(map[string]string{
		"user.name":       "Ada",
		"user.email":      "ada@example.com",
		"gpg.format":      "ssh",
		"user.signingkey": strings.TrimSpace(string(pub)),
		"commit.gpgsign":  "true",
	}), true)
	gitconfig := filepath.Join(home, ".gitconfig")
	require.NoError(t, os.WriteFile(gitconfig, blob, 0o644))

	repo := filepath.Join(dir, "repo")
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		cmd.Env = append(os.Environ(),
			"HOME="+home,
			"GIT_CONFIG_GLOBAL="+gitconfig,
			"GIT_CONFIG_NOSYSTEM=1",
			"SSH_AUTH_SOCK="+sock,
		)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "git %v: %s", args, out)
		return string(out)
	}
	require.NoError(t, os.MkdirAll(repo, 0o755))
	git("init", "-q")
	git("commit", "-q", "--allow-empty", "-m", "signed")
	require.Contains(t, git("cat-file", "commit", "HEAD"), "gpgsig -----BEGIN SSH SIGNATURE-----")
}
