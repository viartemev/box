package sandbox

import "testing"

func TestParseMsbVersion(t *testing.T) {
	for out, want := range map[string]string{
		"msb 0.7.14\n": "0.7.14",
		"msb v0.8.0":   "0.8.0",
		"0.7.14":       "0.7.14",
	} {
		if got, err := parseMsbVersion(out); err != nil || got != want {
			t.Errorf("%q: got %q err %v, want %q", out, got, err, want)
		}
	}
	if _, err := parseMsbVersion("  \n"); err == nil {
		t.Error("пустой вывод: ожидалась ошибка")
	}
}

func TestCheckMsbVersion(t *testing.T) {
	if err := CheckMsbVersion(MsbVersion); err != nil {
		t.Errorf("закреплённая версия: %v", err)
	}
	if err := CheckMsbVersion("0.8.0"); err == nil {
		t.Error("другая версия: ожидалась ошибка")
	}
}
