package azure

import (
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/containerservice/armcontainerservice/v6"
)

func TestReconcile_GrantsNetworkAccess(t *testing.T) {
	setup := func(t *testing.T) (*fakeAzure, *ClusterProvisioner) {
		t.Helper()
		f := newFakeAzure()
		p := NewClusterProvisioner(f.clients())
		if err := p.Create(t.Context(), testSpec()); err != nil {
			t.Fatalf("Create: %v", err)
		}
		f.cluster.Properties.ProvisioningState = ptr("Succeeded")
		f.cluster.Identity = &armcontainerservice.ManagedClusterIdentity{PrincipalID: ptr("principal-1")}
		return f, p
	}

	t.Run("once", func(t *testing.T) {
		f, p := setup(t)
		change, err := p.Reconcile(t.Context(), testSpec())
		if err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		if !change.Changed || len(f.grants) != 1 {
			t.Fatalf("change = %+v, grants = %v; want one grant reported", change, f.grants)
		}
		f.calls = nil
		if change, err = p.Reconcile(t.Context(), testSpec()); err != nil || change.Changed {
			t.Errorf("second Reconcile = %+v, %v; want no change", change, err)
		}
		f.assertNoMutations(t)
	})

	for name, tc := range map[string]struct {
		status  int
		wantErr bool
	}{
		"refused is not fatal":    {403, false},
		"already granted is fine": {409, false},
		"anything else fails":     {500, true},
	} {
		t.Run(name, func(t *testing.T) {
			f, p := setup(t)
			f.grantErr = &azcore.ResponseError{StatusCode: tc.status}
			change, err := p.Reconcile(t.Context(), testSpec())
			if (err != nil) != tc.wantErr {
				t.Errorf("err = %v, want error %v", err, tc.wantErr)
			}
			if change.Changed {
				t.Errorf("reported %v, want no change", change.Details)
			}
		})
	}
}
