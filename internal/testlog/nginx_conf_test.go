package testlog

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestLogLeakGT16GR9Nginx(t *testing.T) {
	sample, err := os.ReadFile("../../deploy/nginx-anvil.conf")
	if err != nil {
		t.Fatal(err)
	}
	run := func(t *testing.T, input string, want []string, exitFailure bool) {
		t.Helper()
		cmd := exec.Command("bash", "../../scripts/nginx_log_check.sh", "--stdin")
		cmd.Stdin = strings.NewReader(input)
		out, err := cmd.CombinedOutput()
		wantOutput := strings.Join(want, "\n") + "\n"
		wantExit := 0
		if exitFailure {
			wantExit = 1
		}
		if string(out) != wantOutput || cmd.ProcessState.ExitCode() != wantExit {
			t.Fatalf("nginx logging check: %v\ngot:\n%swant:\n%s", err, out, wantOutput)
		}
	}
	t.Run("sample", func(t *testing.T) {
		run(t, string(sample), []string{"server 1 PASS", "server 2 PASS", "server 3 PASS", "server 4 PASS"}, false)
	})
	t.Run("batch", func(t *testing.T) {
		bin := t.TempDir()
		err := os.WriteFile(filepath.Join(bin, "nginx"), []byte("#!/bin/sh\ntest \"$1\" = -T && printf '%s\\n' 'server { access_log off; error_log stderr crit; }'\n"), 0700)
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("bash", "../../scripts/nginx_log_check.sh")
		cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
		out, err := cmd.CombinedOutput()
		if err != nil || !strings.HasPrefix(string(out), "server 1 PASS\n") {
			t.Fatalf("nginx -T batch: %v\n%s", err, out)
		}
	})
	t.Run("safe", func(t *testing.T) {
		run(t, "http { server { access_log off; error_log '/var/log/nginx/proxy error.log' crit; location / { return 200 \"};#\"; } } }",
			[]string{"server 1 PASS"}, false)
	})
	t.Run("access", func(t *testing.T) {
		run(t, "server { access_log /var/log/nginx/x.log; error_log stderr crit; }",
			[]string{"server 1 FAIL server 1: access_log enables request logging; server 1: missing access_log off"}, true)
	})
	t.Run("error", func(t *testing.T) {
		run(t, "server { access_log off; error_log /var/log/nginx/e.log error; }",
			[]string{"server 1 FAIL server 1: error_log level is not crit; server 1: missing error_log at crit"}, true)
	})
	t.Run("missing directives", func(t *testing.T) {
		run(t, `server { access_log off; error_log stderr crit; }
server { access_log off; }
server { error_log stderr crit; }
`, []string{
			"server 1 PASS",
			"server 2 FAIL server 2: missing error_log at crit",
			"server 3 FAIL server 3: missing access_log off",
		}, true)
	})
	t.Run("included location", func(t *testing.T) {
		run(t, `# configuration file /etc/nginx/nginx.conf:
http {
    server { access_log off; error_log stderr crit; include /etc/nginx/conf.d/site-location.conf; }
}
# configuration file /etc/nginx/conf.d/site-location.conf:
location / { access_log /var/log/nginx/unsafe.log; }
`, []string{"server 1 FAIL http/server 1/location /: access_log enables request logging"}, true)
	})
	t.Run("distinct include spellings", func(t *testing.T) {
		// In this dump link points to real/child, so the second path opens real/routes.conf.
		run(t, `# configuration file /etc/nginx/nginx.conf:
http {
    include routes.conf;
    include padding.conf;
    server { access_log off; error_log stderr crit; include link/../routes.conf; }
}
# configuration file /etc/nginx/routes.conf:

# configuration file /etc/nginx/padding.conf:

# configuration file /etc/nginx/link/../routes.conf:
location / { access_log /var/log/nginx/unsafe.log; return 200 "ok"; }
`, []string{"server 1 FAIL http/server 1/location /: access_log enables request logging"}, true)
	})
	t.Run("repeated section marker", func(t *testing.T) {
		run(t, `# configuration file /etc/nginx/nginx.conf:
http {
    include padding.conf;
    server { access_log off; error_log stderr crit; include routes.conf; }
}
# configuration file /etc/nginx/routes.conf:
location /first { access_log /var/log/nginx/unsafe.log; }
# configuration file /etc/nginx/padding.conf:

# configuration file /etc/nginx/routes.conf:
location /second { access_log /var/log/nginx/unsafe.log; }
`, []string{"server 1 FAIL http/server 1/location /first: access_log enables request logging; http/server 1/location /second: access_log enables request logging"}, true)
	})
	t.Run("nested glob and repeated include", func(t *testing.T) {
		run(t, `# configuration file /etc/nginx/nginx.conf:
http { include conf.d/*.conf; }
# configuration file /etc/nginx/conf.d/servers.conf:
server { include shared/logging.inc; }
server { include shared/logging.inc; location / { include shared/verbose.inc; } }
# configuration file /etc/nginx/shared/logging.inc:
access_log off; error_log stderr crit;
# configuration file /etc/nginx/shared/verbose.inc:
access_log on;
`, []string{"server 1 PASS", "server 2 FAIL http/server 2/location /: access_log enables request logging"}, true)
	})
	t.Run("section marker comment", func(t *testing.T) {
		run(t, `# configuration file /example/nginx.conf:
http { include conf.d/*.conf; }
# configuration file /example/conf.d/servers.conf:
server { access_log off; error_log stderr crit; }
# configuration file /example/comment-only.conf:
server { access_log logs/access.log; error_log stderr crit; }
`, []string{"server 1 PASS", "server 2 FAIL http/server 2: access_log enables request logging; http/server 2: missing access_log off"}, true)
	})
	t.Run("marker before include", func(t *testing.T) {
		run(t, `# configuration file /example/nginx.conf:
http {
    # The marker below occurs before the include that matches it.
# configuration file /example/conf.d/servers.conf:
    server { access_log on; error_log stderr crit; }
    include conf.d/*.conf;
}
# configuration file /example/conf.d/servers.conf:
server { access_log off; error_log stderr crit; }
`, []string{"server 1 FAIL http/server 1: access_log enables request logging; http/server 1: missing access_log off", "server 2 PASS"}, true)
	})
	t.Run("uppercase request variable", func(t *testing.T) {
		run(t, `http { log_format upper '$REQUEST_URI'; server { access_log off; error_log stderr crit; } }`,
			[]string{"http FAIL log_format upper uses a request variable", "server 1 PASS"}, true)
	})
	for _, pattern := range []string{"conf.d/[ab].conf", "conf.d/[[:alpha:]].conf"} {
		t.Run("unsupported bracket glob "+pattern, func(t *testing.T) {
			run(t, `# configuration file /example/nginx.conf:
http { server { access_log off; error_log stderr crit; include `+pattern+`; } }
# configuration file /example/conf.d/a.conf:
# deliberately empty
`, []string{"server 1 FAIL http/server 1: include " + pattern + " uses an unsupported bracket glob"}, true)
		})
	}
	t.Run("log formats", func(t *testing.T) {
		run(t, `# configuration file /etc/nginx/nginx.conf:
log_format top "$request";
http {
    log_format request_uri "${request_uri}";
    log_format uri "$uri";
    log_format arguments "$args";
    log_format query "$query_string";
    log_format one "$arg_search";
    log_format safe "$request_time";
    server { access_log off; error_log stderr crit; }
}
`, []string{
			"main FAIL log_format top uses a request variable",
			"http FAIL log_format request_uri uses a request variable",
			"http FAIL log_format uri uses a request variable",
			"http FAIL log_format arguments uses a request variable",
			"http FAIL log_format query uses a request variable",
			"http FAIL log_format one uses a request variable",
			"server 1 PASS",
		}, true)
	})
}
