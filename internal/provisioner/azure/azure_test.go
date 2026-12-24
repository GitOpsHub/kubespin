package azure

import (
	"context"
	"net/http"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	azfake "github.com/Azure/azure-sdk-for-go/sdk/azcore/fake"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/containerservice/armcontainerservice/v6"
	aksfake "github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/containerservice/armcontainerservice/v6/fake"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/network/armnetwork/v6"
	netfake "github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/network/armnetwork/v6/fake"
)

// failsWhilePolling is an operation Azure accepts and then fails, which only
// a caller that waits for it can notice.
func failsWhilePolling[T any]() (resp azfake.PollerResponder[T], errResp azfake.ErrorResponder) {
	resp.AddNonTerminalResponse(http.StatusCreated, nil)
	resp.SetTerminalError(http.StatusConflict, "Failed")
	return resp, errResp
}

func fakeOptions(transport policy.Transporter) *arm.ClientOptions {
	return &arm.ClientOptions{ClientOptions: policy.ClientOptions{Transport: transport}}
}

// Writes the next call depends on must wait for their operation to finish;
// creating the cluster must not, because its caller polls Describe.
func TestAdapters_WaitForDependentWrites(t *testing.T) {
	clusters, err := armcontainerservice.NewManagedClustersClient(testSubscription, &azfake.TokenCredential{},
		fakeOptions(aksfake.NewManagedClustersServerTransport(&aksfake.ManagedClustersServer{
			BeginCreateOrUpdate: func(context.Context, string, string, armcontainerservice.ManagedCluster,
				*armcontainerservice.ManagedClustersClientBeginCreateOrUpdateOptions,
			) (azfake.PollerResponder[armcontainerservice.ManagedClustersClientCreateOrUpdateResponse], azfake.ErrorResponder) {
				return failsWhilePolling[armcontainerservice.ManagedClustersClientCreateOrUpdateResponse]()
			},
		})))
	if err != nil {
		t.Fatal(err)
	}
	pools, err := armcontainerservice.NewAgentPoolsClient(testSubscription, &azfake.TokenCredential{},
		fakeOptions(aksfake.NewAgentPoolsServerTransport(&aksfake.AgentPoolsServer{
			BeginCreateOrUpdate: func(context.Context, string, string, string, armcontainerservice.AgentPool,
				*armcontainerservice.AgentPoolsClientBeginCreateOrUpdateOptions,
			) (azfake.PollerResponder[armcontainerservice.AgentPoolsClientCreateOrUpdateResponse], azfake.ErrorResponder) {
				return failsWhilePolling[armcontainerservice.AgentPoolsClientCreateOrUpdateResponse]()
			},
		})))
	if err != nil {
		t.Fatal(err)
	}
	vnets, err := armnetwork.NewVirtualNetworksClient(testSubscription, &azfake.TokenCredential{},
		fakeOptions(netfake.NewVirtualNetworksServerTransport(&netfake.VirtualNetworksServer{
			BeginCreateOrUpdate: func(context.Context, string, string, armnetwork.VirtualNetwork,
				*armnetwork.VirtualNetworksClientBeginCreateOrUpdateOptions,
			) (azfake.PollerResponder[armnetwork.VirtualNetworksClientCreateOrUpdateResponse], azfake.ErrorResponder) {
				return failsWhilePolling[armnetwork.VirtualNetworksClientCreateOrUpdateResponse]()
			},
		})))
	if err != nil {
		t.Fatal(err)
	}
	subnets, err := armnetwork.NewSubnetsClient(testSubscription, &azfake.TokenCredential{},
		fakeOptions(netfake.NewSubnetsServerTransport(&netfake.SubnetsServer{
			BeginCreateOrUpdate: func(context.Context, string, string, string, armnetwork.Subnet,
				*armnetwork.SubnetsClientBeginCreateOrUpdateOptions,
			) (azfake.PollerResponder[armnetwork.SubnetsClientCreateOrUpdateResponse], azfake.ErrorResponder) {
				return failsWhilePolling[armnetwork.SubnetsClientCreateOrUpdateResponse]()
			},
		})))
	if err != nil {
		t.Fatal(err)
	}

	ctx := t.Context()
	aks := realCluster{clusters: clusters, agentPools: pools}
	network := realNetwork{vnets: vnets, subnets: subnets}

	if err := aks.CreateOrUpdate(ctx, "rg", "c", armcontainerservice.ManagedCluster{}); err != nil {
		t.Errorf("CreateOrUpdate waited for the cluster: %v", err)
	}
	for name, err := range map[string]error{
		"Update":                       aks.Update(ctx, "rg", "c", armcontainerservice.ManagedCluster{}),
		"CreateOrUpdateAgentPool":      aks.CreateOrUpdateAgentPool(ctx, "rg", "c", "p", armcontainerservice.AgentPool{}),
		"CreateOrUpdateVirtualNetwork": network.CreateOrUpdateVirtualNetwork(ctx, "rg", "v", armnetwork.VirtualNetwork{}),
		"CreateOrUpdateSubnet":         network.CreateOrUpdateSubnet(ctx, "rg", "v", "s", armnetwork.Subnet{}),
	} {
		if code(err) != http.StatusConflict {
			t.Errorf("%s: err = %v, want the operation's own failure", name, err)
		}
	}
}
