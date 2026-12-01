package main

import (
	"strings"
	"testing"
)

func TestBBUpValidatesNameAndArgsBeforeMachineState(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	// A running regular session sandbox must still be rejected as a machine name.
	t.Setenv("FAKE_MSB_LS", `[{"name":"box-box-12345","running":true}]`)
	fakeMsb(t, "")

	if err := machineUp([]string{"box-box-12345", "--proxy-port", "38880"}); err == nil || !strings.Contains(err.Error(), "box-machine-") {
		t.Fatalf("некорректное имя машины не отклонено: %v", err)
	}
	if err := machineUp([]string{"box-machine-abc", "--proxy-port", "38880", "extra"}); err == nil || !strings.Contains(err.Error(), "использование") {
		t.Fatalf("лишние аргументы после --proxy-port не отклонены: %v", err)
	}
}
