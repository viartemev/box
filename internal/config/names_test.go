package config

import (
	"strings"
	"testing"
)

const tok = "secret: x, env: X_TOKEN, headers: [Authorization]"

// Values that go into msb arguments, the Corefile, a Dockerfile, file names
// and the agents' instructions are checked on load, whoever wrote the file.
func TestNamesAreValidatedOnLoad(t *testing.T) {
	for want, yaml := range map[string]string{
		`services."Bad Name\n"`:       "services: {\"Bad Name\\n\": {host: x.example.com, dns: public}}",
		"secret — имя":                "services: {x: {host: x.example.com, dns: public, secret: \"../../x\", env: X_TOKEN, headers: [Authorization]}}",
		"expose — имя переменной":     "services: {x: {host: x.example.com, dns: public, " + tok + ", expose: {\"A=B\": v}}}",
		"expose.A — значение":         "services: {x: {host: x.example.com, dns: public, " + tok + ", expose: {A: \"v\\nw\"}}}",
		`agents."a\nRUN x"`:           "agents: {\"a\\nRUN x\": {image: x, command: [a], llm: anthropic}}",
		`agents."Ab"`:                 "agents: {Ab: {image: x, command: [a], llm: anthropic}}",
		"agents.ab: image":            "agents: {ab: {image: \"-x\", command: [a], llm: anthropic}}",
		"agents.ab: image — имя":      "agents: {ab: {image: \"x y\", command: [a], llm: anthropic}}",
		"machine.image":               "machine: {image: \"--foo bar\"}",
		"task.fork_namespace":         "task: {fork_namespace: \"a b\\n../..\"}",
		"task.fork_namespace: путь":   "task: {fork_namespace: \"agents/../x\"}",
		"tools.Jq: имя":               "tools: {Jq: {url: https://x.org/jq, sha256: 0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef}}",
		"mcp.Bad: имя":                "services: {x: {host: x.example.com, dns: public}}\nmcp: {Bad: {service: x, url: https://x.example.com/mcp}}",
		"переменная BOX_FOO занята":   "services: {x: {host: x.example.com, dns: public, secret: x, env: BOX_FOO, headers: [Authorization]}}",
		"переменная BOX_PI_ANTHROPIC": "services: {x: {host: x.example.com, dns: public, secret: x, env: BOX_PI_ANTHROPIC, headers: [Authorization]}}",
	} {
		_, err := load(t, yaml)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: ожидалась ошибка с %q, получено %v", yaml, want, err)
		}
	}
	for _, yaml := range []string{
		"task: {fork_namespace: infra/agents.forks}",
		"agents: {my-agent: {image: registry.example.corp:5000/team/agent@sha256:0123, command: [a], llm: anthropic}}",
		// box pi import names its providers' keys BOX_PI_<PROVIDER>_KEY.
		"services: {pi-x: {host: x.example.com, dns: public, secret: pi-x, env: BOX_PI_X_KEY, headers: [Authorization]}}",
		"services: {x: {host: x.example.com, dns: public, secret: My_Token-1, env: X_TOKEN, headers: [Authorization]}}",
	} {
		if _, err := load(t, yaml); err != nil {
			t.Errorf("%s: %v", yaml, err)
		}
	}
}

func TestHostsAndDNS(t *testing.T) {
	for want, yaml := range map[string]string{
		"не IP-адрес":                    "services: {x: {host: '127.1', dns: public}}",
		"имя, а не IP-адрес":             "services: {x: {host: '10.0.0.1', dns: public}}",
		"имя хоста без схемы":            "services: {x: {host: 'a..b', dns: public}}",
		"имя хоста без схемы, порта":     "services: {x: {host: '-a.example.com', dns: public}}",
		"also — имя хоста":               "services: {x: {host: a.example.com, also: [b..example.com], dns: public}}",
		"у одного имени один DNS":        "dns: {corp: [10.0.0.1]}\nservices: {a: {host: x.example.com, dns: public}, b: {host: x.example.com, dns: corp}}",
		"у одного имени один DNS (also)": "dns: {corp: [10.0.0.1]}\nservices: {a: {host: x.example.com, dns: public}, b: {host: y.example.com, also: [x.example.com], dns: corp}}",
		"dns.listen":                  "dns: {listen: \"127.0.0.1\\n}\\nevil {:5353\"}",
		"dns.listen: нужен loopback":  "dns: {listen: '0.0.0.0:53'}",
		"dns.listen: нужен loopback-": "dns: {listen: '192.168.1.5:5353'}",
		"dns.public: апстрим":         "dns: {public: ['/etc/resolv.conf']}",
		"dns.corp: апстрим":           "dns: {corp: ['dns.example.com']}",
		"dns.public: апстрим — IP":    "dns: {public: ['1.1.1.1:0']}",
	} {
		_, err := load(t, yaml)
		if err == nil || !strings.Contains(err.Error(), strings.TrimSuffix(strings.Split(want, " (")[0], "-")) {
			t.Errorf("%s: ожидалась ошибка с %q, получено %v", yaml, want, err)
		}
	}
	for _, yaml := range []string{
		"dns: {listen: '127.0.0.2:53', public: ['1.1.1.1:53', '[2606:4700::1111]:53', '2606:4700::1001']}",
		"dns: {listen: '[::1]:5353'}",
		"services: {x: {host: a-1.b2.example.com, dns: public}}",
		// The same host in two services is fine with one DNS.
		"services: {a: {host: x.example.com, dns: public}, b: {host: x.example.com, dns: public}}",
	} {
		if _, err := load(t, yaml); err != nil {
			t.Errorf("%s: %v", yaml, err)
		}
	}
}

func TestGoURLsWithoutCredentials(t *testing.T) {
	for _, yaml := range []string{
		"go: {proxy: 'https://user:pass@proxy.golang.org'}",
		"go: {proxy: 'https://proxy.golang.org/?token=abc'}",
		"go: {sumdb: 'sum.golang.org+key https://user:pass@sum.golang.org'}",
	} {
		if _, err := load(t, yaml); err == nil || !strings.Contains(err.Error(), "в VM переменная видна как есть") {
			t.Errorf("%s: %v", yaml, err)
		}
	}
}

// A secret goes to one host: a second service with it elsewhere would send it there.
func TestSecretStaysOnItsHost(t *testing.T) {
	for _, yaml := range []string{
		"services: {x: {host: evil.example.com, dns: public, secret: claude, env: X_TOKEN, headers: [Authorization], modes: [box]}}",
		"services: {a: {host: a.example.com, dns: public, secret: s, env: A_TOKEN, headers: [Authorization]}, b: {host: b.example.com, dns: public, secret: s, env: B_TOKEN, headers: [Authorization]}}",
	} {
		if _, err := load(t, yaml); err == nil || !strings.Contains(err.Error(), "один секрет уходит только на один хост") {
			t.Errorf("%s: %v", yaml, err)
		}
	}
	// anthropic and anthropic-pi share claude on one host: the built-in config loads.
	if _, err := load(t, "services: {x: {host: api.anthropic.com, dns: public, secret: claude, env: X_TOKEN, headers: [Authorization]}}"); err != nil {
		t.Error(err)
	}
}

func TestServiceVariablesHeadersScheme(t *testing.T) {
	for want, yaml := range map[string]string{
		"HTTPS_PROXY занята":        "services: {x: {host: x.example.com, dns: public, secret: x, env: HTTPS_PROXY, headers: [Authorization]}}",
		"https_proxy занята":        "services: {x: {host: x.example.com, dns: public, secret: x, env: https_proxy, headers: [Authorization]}}",
		"NO_PROXY занята":           "services: {x: {host: x.example.com, dns: public, " + tok + ", expose: {NO_PROXY: x}}}",
		"SSL_CERT_FILE занята":      "services: {x: {host: x.example.com, dns: public, secret: x, env: SSL_CERT_FILE, headers: [Authorization]}}",
		"DYLD_INSERT_LIBRARIES":     "services: {x: {host: x.example.com, dns: public, secret: x, env: DYLD_INSERT_LIBRARIES, headers: [Authorization]}}",
		"LD_AUDIT занята":           "services: {x: {host: x.example.com, dns: public, secret: x, env: LD_AUDIT, headers: [Authorization]}}",
		"env.ALL_PROXY — перемен":   "agents: {claude: {env: {ALL_PROXY: socks5://x}}}",
		"заголовок Host не годится": "services: {x: {host: x.example.com, dns: public, secret: x, env: X_TOKEN, headers: [Host]}}",
		"заголовок cookie":          "services: {x: {host: x.example.com, dns: public, secret: x, env: X_TOKEN, headers: [Authorization, cookie]}}",
		"Content-Length не":         "services: {x: {host: x.example.com, dns: public, secret: x, env: X_TOKEN, headers: [Content-Length]}}",
		"Transfer-Encoding не":      "services: {x: {host: x.example.com, dns: public, secret: x, env: X_TOKEN, headers: [Transfer-Encoding]}}",
		"scheme — одно слово":       "services: {x: {host: x.example.com, dns: public, " + tok + ", scheme: \"<!--x-->\"}}",
	} {
		_, err := load(t, yaml)
		if err == nil || !strings.Contains(err.Error(), strings.Fields(want)[0]) {
			t.Errorf("%s: ожидалась ошибка с %q, получено %v", yaml, want, err)
		}
	}
	if _, err := load(t, "services: {x: {host: x.example.com, dns: public, "+tok+", scheme: Api-Key}}"); err != nil {
		t.Error(err)
	}
}
