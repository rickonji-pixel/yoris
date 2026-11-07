package main

import (
	"reflect"
	"testing"
	"time"
)

func TestBudgetDefaultsAndExplicitOptions(t *testing.T) {
	o, rest, err := parseOptions([]string{"run", "goal"})
	if err != nil || o.maxTurns != 12 || o.maxCalls != 24 || o.timeout != 5*time.Minute || !reflect.DeepEqual(rest, []string{"run", "goal"}) {
		t.Fatalf("options=%+v rest=%v err=%v", o, rest, err)
	}
	o, rest, err = parseOptions([]string{"--max-turns", "20", "run", "goal", "--max-calls", "40", "--timeout", "10m"})
	if err != nil || o.maxTurns != 20 || o.maxCalls != 40 || o.timeout != 10*time.Minute || !reflect.DeepEqual(rest, []string{"run", "goal"}) {
		t.Fatalf("options=%+v rest=%v err=%v", o, rest, err)
	}
}
func TestBudgetRejectsMissingOrInvalidValues(t *testing.T) {
	for _, key := range []string{"--max-turns", "--max-calls", "--timeout"} {
		t.Run(key+" missing", func(t *testing.T) {
			if _, _, err := parseOptions([]string{key}); err == nil {
				t.Fatal("missing value accepted")
			}
		})
		for _, value := range []string{"0", "-1", "no", "1.5", "9999999999999999999999999999"} {
			t.Run(key+"="+value, func(t *testing.T) {
				if _, _, err := parseOptions([]string{"run", "goal", key, value}); err == nil {
					t.Fatal("invalid value accepted")
				}
			})
		}
	}
}
