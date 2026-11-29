package serviceaccount

const NamePageSize = 100

// PrincipalName is one agent's backing principal in auth's service-principal
// directory. OrganizationID and Deleted let core check a budget's target
// agent belongs to the acting organization; older auth builds omit them, so a
// zero OrganizationID means "unknown", never "no organization".
type PrincipalName struct {
	UserID         uint   `json:"user_id"`
	Name           string `json:"name"`
	OrganizationID uint   `json:"organization_id,omitempty"`
	Deleted        bool   `json:"deleted,omitempty"`
}
