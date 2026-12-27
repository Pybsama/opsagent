package outcomes_test

import (
	"strings"
	"testing"

	"github.com/sky-bai/opsagent/pkg/outcomes"
)

const accessLine = criTime + ` stderr F {"message":"request.done","method":"POST","path":"/checkout","status":200,"duration":0}`

func TestRequestMessageMixedStream(t *testing.T) {
	opts := outcomes.CRIOptions{Options: options(), RequestMessage: "request.done", Method: "POST", Route: "/checkout"}
	// A later startup message must not move the implicit window. Neither
	// nested fields, untrusted timestamps nor a URI should affect counting.
	in := strings.Join([]string{
		strings.Replace(accessLine, "09:00:00", "08:59:00", 1),
		accessLine,
		criTime + ` stdout F  {"service":"labels","time":"later","message":"request.done","method":"POST","path":"/checkout","duration":86400000,"status":503,"response":{"outcome":"success","body":"secret"}}`,
		criTime + ` stdout F {"data":{"message":"request.done"}}`,
		strings.Replace(accessLine, `"/checkout"`, `"/other","uri":"/checkout"`, 1),
		"2026-01-10T00:00:00Z stderr F [debug] request.done /checkout",
	}, "\n")
	r := readCRI(t, in, opts)
	if r.Lines != 6 || r.Filtered != 3 || r.Outside != 1 || r.Matched != 2 || r.Stdout != 1 || r.Stderr != 1 ||
		r.P50MS != 0 || r.P95MS != 86400000 || r.Errors5xx != 1 || r.Unknown != 2 || r.FailureRate != nil {
		t.Fatal(r)
	}
	opts.Batch = true
	opts.Duration = 0
	r = readCRI(t, criTime+" stdout F hello", opts)
	if r.Filtered != 1 || r.Matched != 0 || !r.Start.IsZero() || !r.End.IsZero() {
		t.Fatal(r)
	}
}

func TestRequestMessageInvalidRows(t *testing.T) {
	opts := outcomes.CRIOptions{Options: options(), RequestMessage: "request.done", Method: "POST", Route: "/checkout"}
	for _, bad := range []string{
		"invalid stdout F hello", "2026-02-30T00:00:00Z stderr F hello",
		criTime + " stdout P fragment", criTime + " stderr F \xff", criTime + ` stdout F {"message":`,
		criTime + ` stderr F {"extra":{"id":1,"id":2}}`,
		criTime + ` stdout F {"service":"secret"}`,
		strings.Replace(accessLine, `"path"`, `"uri"`, 1),
		strings.Replace(accessLine, `"method":"POST"`, `"method":"get"`, 1),
		strings.Replace(accessLine, "200", "600", 1),
		strings.Replace(accessLine, `"duration"`, `"duration_ms"`, 1),
		strings.Replace(accessLine, ":0}", `:"secret"}`, 1),
		strings.Replace(accessLine, ":0}", ":-1}", 1),
		strings.Replace(accessLine, ":0}", ":86400001}", 1),
		strings.Replace(accessLine, ":0}", ":0.5}", 1),
		strings.NewReplacer("/checkout", "/other", ":0}", ":1e3}").Replace(accessLine),
	} {
		rejectCRI(t, strings.NewReader(accessLine+"\n"+bad), opts)
	}
	for _, name := range []string{"secret\n", "bad message", strings.Repeat("x", 129)} {
		opts.RequestMessage = name
		if opts.Validate() == nil {
			t.Fatal("bad message identifier accepted")
		}
	}
	opts.RequestMessage = "request.done"
	opts.Options = withMapping(t)
	if opts.Validate() == nil {
		t.Fatal("mapping accepted")
	}
	opts.Options = options()
	rejectCRI(t, strings.NewReader(criRow), opts)
}
