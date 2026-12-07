package weeklyreport

type searchRequest struct {
	Events  []string `json:"event_types,omitempty"`
	Include bool     `json:"with_content" db:"with_content"`
}
