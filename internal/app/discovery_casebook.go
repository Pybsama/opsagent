package app

import (
	"encoding/json"
	"errors"
)

type caseRecall struct {
	Status     string          `json:"status"`
	References []caseReference `json:"references,omitempty"`
}

func (c *monitorConfig) loadCasebook(path string) error {
	if path == "" && c.caseEnv == "" {
		return nil
	}
	if path == "" || !alertLabel.MatchString(c.caseEnv) || !c.stream.discover || !c.stream.rca || c.demo {
		return errors.New("--casebook 和 --casebook-env 需同时指定且仅适用于 --discovery-rca")
	}
	book, err := readCasebook(path)
	if err != nil {
		return err
	}
	c.book = book
	return nil
}

// Called after notification and optional ranking, before journal persistence.
// Rebuild the same evidence projection as the ranker, never use its choice
// or let a historical reference become an input to its own retrieval.
func (c monitorConfig) recallCases(e *incident) {
	d := e.Discovery
	if c.book == nil || d == nil || d.State != "ready" || d.End.IsZero() {
		return
	}
	for _, row := range d.Routes {
		if row.RCA == nil {
			continue
		}
		recall := &caseRecall{Status: "insufficient"}
		row.RCA.Recall = recall
		var signals []string
		for _, candidate := range discoveryEvidence(row).Candidates {
			// A dependency conflicting with the service window needs review.
			if len(candidate.Counter) == 0 {
				signals = append(signals, candidate.ID)
			}
		}
		if len(signals) == 0 {
			continue
		}
		recall.Status = "no_match"
		for _, hit := range c.book.find(c.caseEnv, c.service, d.End, signals) {
			recall.References = append(recall.References, hit.reference())
		}
		if len(recall.References) > 0 {
			recall.Status = "matched"
		}
	}
	// A large existing incident must remain writable even without room for
	// the optional annotations. Never drop current observations to fit them.
	if raw, err := json.Marshal(e); err != nil || len(raw) > incidentBytes(e) {
		for _, row := range d.Routes {
			if row.RCA != nil {
				row.RCA.Recall = nil
			}
		}
	}
}
