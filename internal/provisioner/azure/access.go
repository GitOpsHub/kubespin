package azure

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/authorization/armauthorization/v2"
	"github.com/google/uuid"

	"github.com/GitOpsHub/kubespin/internal/core"
	"github.com/GitOpsHub/kubespin/internal/provisioner"
)

// networkContributorRole is the built-in role's ID, the same in every tenant.
const networkContributorRole = "4d97b98b-1d4f-4787-a291-c67834d212e7"

// authorizationAPI grants roles.
type authorizationAPI interface {
	GetRoleAssignment(ctx context.Context, scope, name string) error
	CreateRoleAssignment(ctx context.Context, scope, name, principalID, roleDefinitionID string) error
}

type realAuthorization struct {
	assignments *armauthorization.RoleAssignmentsClient
}

func (r realAuthorization) GetRoleAssignment(ctx context.Context, scope, name string) error {
	if _, err := r.assignments.Get(ctx, strings.TrimPrefix(scope, "/"), name, nil); err != nil {
		return fmt.Errorf("authorization: get role assignment %s: %w", name, err)
	}
	return nil
}

func (r realAuthorization) CreateRoleAssignment(ctx context.Context, scope, name, principalID, roleDefinitionID string) error {
	_, err := r.assignments.Create(ctx, strings.TrimPrefix(scope, "/"), name, armauthorization.RoleAssignmentCreateParameters{
		Properties: &armauthorization.RoleAssignmentProperties{
			PrincipalID:      ptr(principalID),
			RoleDefinitionID: ptr(roleDefinitionID),
			// Stated so Azure does not look up an identity that may not have
			// replicated through the directory yet.
			PrincipalType: ptr(armauthorization.PrincipalTypeServicePrincipal),
		},
	}, nil)
	if err != nil {
		return fmt.Errorf("authorization: create role assignment %s: %w", name, err)
	}
	return nil
}

// ensureNetworkAccess lets the cluster's identity manage load balancers in the
// subnets its nodes use. AKS grants this itself only for a network it creates;
// without it an internal load balancer never gets an address.
//
// It runs once the cluster exists, because a system-assigned identity has no
// principal before then. Granting roles takes more than Contributor, so being
// refused is a warning naming the fix rather than a failed apply. A grant on
// an operator-owned subnet outlives the cluster, naming a deleted identity.
func (p *ClusterProvisioner) ensureNetworkAccess(
	ctx context.Context, spec core.ClusterSpec, change *provisioner.Change,
) error {
	n := names{spec}
	cluster, err := p.c.cluster.Get(ctx, n.resourceGroup(), n.cluster())
	if err != nil {
		return fmt.Errorf("reading %s before granting network access: %w", spec.ID, err)
	}
	if cluster.Identity == nil || deref(cluster.Identity.PrincipalID) == "" {
		return nil // an operator-supplied identity is the operator's to grant
	}
	principal := deref(cluster.Identity.PrincipalID)

	pools, err := p.listAgentPools(ctx, spec)
	if err != nil {
		return err
	}
	var subnets []string
	for _, pool := range pools {
		if pool.Properties == nil {
			continue
		}
		if subnet := deref(pool.Properties.VnetSubnetID); subnet != "" && !slices.Contains(subnets, subnet) {
			subnets = append(subnets, subnet)
		}
	}

	for _, subnet := range subnets {
		// Deterministic, so a repeat run finds its own grant.
		name := uuid.NewSHA1(uuid.NameSpaceURL,
			[]byte(strings.ToLower(subnet)+"|"+principal+"|"+networkContributorRole)).String()
		err := p.c.authorization.GetRoleAssignment(ctx, subnet, name)
		if err == nil {
			continue
		}
		if code(err) != 404 {
			return fmt.Errorf("checking network access for %s: %w", spec.ID, err)
		}

		err = p.c.authorization.CreateRoleAssignment(ctx, subnet, name, principal,
			"/subscriptions/"+p.c.subscription+"/providers/Microsoft.Authorization/roleDefinitions/"+networkContributorRole)
		switch code(err) {
		case 409: // the same grant already exists under another name
			continue
		case 403:
			p.c.logger.Warn("Network Access Not Granted",
				"subnet", subnet, "reason", "not allowed to assign roles; internal load balancers will not work",
				"next", fmt.Sprintf("have an Owner run: az role assignment create --assignee-object-id %s "+
					"--assignee-principal-type ServicePrincipal --role \"Network Contributor\" --scope %s", principal, subnet),
				"error", err)
			continue
		}
		if err != nil {
			return fmt.Errorf("granting network access for %s: %w", spec.ID, err)
		}
		p.c.logger.Info("Granted Network Access", "subnet", subnet)
		record(change, "grant the cluster identity Network Contributor on "+subnet)
	}
	return nil
}
