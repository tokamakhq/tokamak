package auth

import (
	"context"
	"fmt"

	"tokamak/contract/serviceaccount"
)

func (c *RBACAdminClient) ServicePrincipalNames(ctx context.Context, after uint) ([]serviceaccount.PrincipalName, error) {
	var body struct {
		Data []serviceaccount.PrincipalName `json:"data"`
	}
	if err := c.directoryGet(ctx, fmt.Sprintf("users/service-principal-names?after=%d", after), &body); err != nil {
		return nil, err
	}
	return body.Data, nil
}

// AgentOrganization reports the organization of the live agent whose backing
// principal is principalUserID. It reads the same directory page the name job
// does, starting just before the id. An unknown principal, a deleted agent or
// an auth build that does not report organizations answers found=false.
func (c *RBACAdminClient) AgentOrganization(ctx context.Context, principalUserID uint) (uint, bool, error) {
	if principalUserID == 0 {
		return 0, false, nil
	}
	names, err := c.ServicePrincipalNames(ctx, principalUserID-1)
	if err != nil {
		return 0, false, err
	}
	if len(names) == 0 || names[0].UserID != principalUserID || names[0].Deleted || names[0].OrganizationID == 0 {
		return 0, false, nil
	}
	return names[0].OrganizationID, true, nil
}
