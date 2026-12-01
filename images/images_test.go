package images

import (
	"bytes"
	"regexp"
	"strings"
	"testing"
)

const base = "box-base:latest"

var baseEnv = []string{
	"PATH=/home/agent/go/bin:/usr/local/go/bin:/opt/box/tools/bin:/usr/local/bin:/usr/bin:/bin",
	"NODE_VERSION=22.23.5",
	"DO_NOT_TRACK=1",
}

func agents() []MachineAgent {
	return []MachineAgent{
		{Name: "claude", Image: "box-claude:latest", Env: append(baseEnv[:3:3], "DISABLE_TELEMETRY=1", "DISABLE_AUTOUPDATER=1")},
		{Name: "codex", Image: "box-codex:latest", Env: append(baseEnv[:3:3], "CODEX_HOME=/home/agent/.codex")},
		{Name: "pi", Image: "box-pi:latest", Env: append(baseEnv[:3:3], "PI_OFFLINE=1", "PI_TELEMETRY=0")},
	}
}

func TestMachineDockerfileTakesEachAgentInOrder(t *testing.T) {
	got, err := MachineDockerfile(base, baseEnv, agents())
	if err != nil {
		t.Fatal(err)
	}
	df := string(got)
	// The agent stages and the copies follow machine.agents: a later agent wins a file both changed.
	order := []string{
		"FROM box-base:latest AS base-files",
		"FROM box-claude:latest AS agent0",
		"FROM box-codex:latest AS agent1",
		"FROM box-pi:latest AS agent2",
		"\nFROM box-base:latest\n",
		"COPY --from=agent0 /box-agent-files/root/ /",
		"COPY --from=agent0 --chown=agent:agent /box-agent-files/home/ /home/agent/",
		"COPY --from=agent1 /box-agent-files/root/ /",
		"COPY --from=agent2 /box-agent-files/root/ /",
		"ENV DISABLE_TELEMETRY=\"1\"",
	}
	at := 0
	for _, s := range order {
		i := strings.Index(df[at:], s)
		if i < 0 {
			t.Fatalf("нет %q после позиции %d:\n%s", s, at, df)
		}
		at += i + len(s)
	}
	// No agent version is repeated here: the machine is made of the agent images.
	if strings.Contains(df, "npm install") {
		t.Errorf("образ машины ставит агентов сам:\n%s", df)
	}
}

func TestMachineDockerfileIsDeterministic(t *testing.T) {
	first, err := MachineDockerfile(base, baseEnv, agents())
	if err != nil {
		t.Fatal(err)
	}
	for range 20 {
		got, _ := MachineDockerfile(base, baseEnv, agents())
		if !bytes.Equal(got, first) {
			t.Fatalf("другой Dockerfile из тех же агентов:\n%s\n---\n%s", got, first)
		}
	}
}

func TestMachineDockerfileEnv(t *testing.T) {
	tests := []struct {
		name    string
		agents  []MachineAgent
		wantEnv string // the ENV instruction, "" if none
		wantErr string
	}{
		{
			name:    "агентов в порядке machine.agents, без PATH и того, что уже в box-base",
			agents:  agents(),
			wantEnv: "ENV DISABLE_TELEMETRY=\"1\" \\\n    DISABLE_AUTOUPDATER=\"1\" \\\n    CODEX_HOME=\"/home/agent/.codex\" \\\n    PI_OFFLINE=\"1\" \\\n    PI_TELEMETRY=\"0\"\n",
		},
		{
			name:    "без агентов — box-base как есть",
			agents:  nil,
			wantEnv: "",
		},
		{
			name: "одинаковая переменная двух агентов — один раз; изменённая переменная box-base — переносится",
			agents: []MachineAgent{
				{Name: "a", Image: "a:latest", Env: []string{"PATH=/opt/a/bin:/usr/bin", "SHARED=1", "DO_NOT_TRACK=0"}},
				{Name: "b", Image: "b:latest", Env: []string{"SHARED=1"}},
			},
			wantEnv: "ENV SHARED=\"1\" \\\n    DO_NOT_TRACK=\"0\"\n",
		},
		{
			name:    "значение экранируется: $ в Dockerfile раскрылся бы",
			agents:  []MachineAgent{{Name: "a", Image: "a:latest", Env: []string{`X=a "b" $HOME \n`, "EMPTY="}}},
			wantEnv: `ENV X="a \"b\" \$HOME \\n" \` + "\n" + `    EMPTY=""` + "\n",
		},
		{
			name: "разные значения у двух агентов — ошибка",
			agents: []MachineAgent{
				{Name: "a", Image: "a:latest", Env: []string{"HOME_DIR=/a"}},
				{Name: "b", Image: "b:latest", Env: []string{"HOME_DIR=/b"}},
			},
			wantErr: "агенты a и b задают HOME_DIR по-разному",
		},
		{
			name:    "перевод строки в значении — ошибка",
			agents:  []MachineAgent{{Name: "a", Image: "a:latest", Env: []string{"X=1\nRUN rm -rf /"}}},
			wantErr: `переменную "X" нельзя перенести`,
		},
		{
			name:    "имя образа с пробелом — ошибка",
			agents:  []MachineAgent{{Name: "a", Image: "a:latest AS x"}},
			wantErr: "такое имя не годится",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := MachineDockerfile(base, baseEnv, tt.agents)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("ошибка %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			df := string(got)
			env := ""
			if i := strings.Index(df, "\nENV "); i >= 0 {
				env = df[i+1:]
			}
			if env != tt.wantEnv {
				t.Errorf("ENV:\n%s\nwant:\n%s\nDockerfile:\n%s", env, tt.wantEnv, df)
			}
		})
	}
}

// In one ENV instruction every $PATH expands to the value before it, so a
// second PATH= silently drops what the first one added (box tools went missing).
func TestBasePathSetOnce(t *testing.T) {
	data, err := FS.ReadFile("base/Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	paths := regexp.MustCompile(`(?m)\bPATH=(\S+)`).FindAllStringSubmatch(string(data), -1)
	if len(paths) != 1 {
		t.Fatalf("PATH задан %d раз, нужен один", len(paths))
	}
	for _, dir := range []string{"/opt/box/tools/bin", "/usr/local/go/bin", "/home/agent/go/bin"} {
		if !strings.Contains(paths[0][1], dir) {
			t.Errorf("в PATH нет %s: %s", dir, paths[0][1])
		}
	}
}
