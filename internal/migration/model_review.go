package migration

import (
	"encoding/json"
	"slices"

	"docreview/internal/review"
)

// Older releases could store a ready documentation patch based only on model
// association. Recheck the stored report before accepting its approval.
func modelReviewRequired(job *Job) bool {
	if job.Target != nil || job.Patch == "" && !job.patchPresent {
		return false
	}
	var report review.Report
	return json.Unmarshal(job.Report, &report) != nil || slices.ContainsFunc(report.Findings, func(f review.Finding) bool {
		return f.MatchedBy == "model_tool"
	})
}
