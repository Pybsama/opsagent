package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
)

func fixture(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("../../cri/mixed.cri")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestMixedSummary(t *testing.T) {
	var out bytes.Buffer
	if err := run(context.Background(), strings.NewReader(fixture(t)), &out); err != nil {
		t.Fatal(err)
	}
	want := "6 lines\n2 matched\n4 filtered\nP95 2100ms\n2 unknown business outcomes\nfailure rate unavailable\n"
	if out.String() != want {
		t.Fatalf("summary:\n%s", out.String())
	}
}

func TestWindowIncludesStartButNotEnd(t *testing.T) {
	const request = ` stdout F {"message":"request.done","method":"POST","path":"/checkout","duration":%d,"status":200}` + "\n"
	input := "2026-01-08T01:30:00Z" + fmt.Sprintf(request, 75) + "2026-01-08T01:35:00Z" + fmt.Sprintf(request, 99)
	var out bytes.Buffer
	if err := run(context.Background(), strings.NewReader(input), &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "1 matched\n0 filtered\nP95 75ms\n") {
		t.Fatalf("summary:\n%s", out.String())
	}
}

func TestMalformedMatchingRequestFailsClosed(t *testing.T) {
	const marker = "secret-payload-marker"
	bad := `2026-01-08T01:34:30Z stdout F {"message":"request.done","method":"POST","path":"/checkout","duration":"` + marker + `","status":200}` + "\n"
	var out bytes.Buffer
	err := run(context.Background(), strings.NewReader(fixture(t)+bad), &out)
	if err == nil || out.Len() != 0 {
		t.Fatalf("expected no partial summary: %q %v", out.String(), err)
	}
	for _, leaked := range []string{marker, `"message"`, `"/checkout"`} {
		if strings.Contains(err.Error(), leaked) {
			t.Fatalf("error leaked input: %v", err)
		}
	}
}
