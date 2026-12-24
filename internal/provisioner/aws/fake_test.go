package aws

import (
	"context"
	"encoding/base64"
	"fmt"
	"log/slog"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/eks"
	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	"github.com/aws/smithy-go"
	"k8s.io/client-go/rest"

	"github.com/GitOpsHub/kubespin/internal/core"
)

// fakeAWS stands in for EKS, IAM, and EC2, recording every call by name so
// tests can assert which calls were made — which is how "reconcile changed
// nothing" is held to making no mutating calls at all.
type fakeAWS struct {
	calls []string

	cluster           *ekstypes.Cluster
	lastCreateCluster *eks.CreateClusterInput
	lastUpdateConfig  *eks.UpdateClusterConfigInput
	kube              fakeNodePools
	updatePolls       int
	updateStatus      ekstypes.UpdateStatus
	nodeGroups        map[string]*ekstypes.Nodegroup
	addons            map[string]*ekstypes.Addon // name -> addon
	roles             map[string]string          // name -> arn
	rolePolicy        map[string]string          // name -> assume role policy document
	attached          map[string][]string
	instanceProfiles  map[string][]string // role name -> instance profile names it belongs to
	oidc              map[string]string   // arn -> url host
	sgRules           []ec2types.SecurityGroupRule
	inlinePolicies    map[string]map[string]string // role -> policy name -> URL-encoded document
	podIdentities     []ekstypes.PodIdentityAssociation

	// onCreateNodegroup, when set, sees every CreateNodegroup request.
	onCreateNodegroup func(*eks.CreateNodegroupInput)

	// nodeGroupDeletePolls models the real asynchrony of DeleteNodegroup: how
	// many ListNodegroups calls a deleted node group survives before it is
	// actually gone. Zero deletes it immediately.
	nodeGroupDeletePolls int
	deletingNodeGroups   map[string]int

	vpcs           map[string]*ec2types.Vpc
	subnets        map[string]*ec2types.Subnet
	igws           map[string]*ec2types.InternetGateway
	routeTables    map[string]*ec2types.RouteTable
	securityGroups map[string]*ec2types.SecurityGroup
	vpcDNS         map[string]*vpcDNS // vpc id -> DNS attributes
	nextResource   int

	// instanceTypes, offerings, and spotPrices back core.InstanceTypeAuto
	// resolution. instanceTypes is returned as-is, as if EC2 had already
	// applied the request's server-side filters.
	instanceTypes []ec2types.InstanceTypeInfo
	offerings     []ec2types.InstanceTypeOffering
	spotPrices    []ec2types.SpotPrice

	// deleteVPCDependencyErrors makes the next N DeleteVpc calls fail with
	// DependencyViolation before succeeding, modeling an ENI that has not
	// finished detaching yet.
	deleteVPCDependencyErrors int
}

func newFakeAWS() *fakeAWS {
	return &fakeAWS{
		nodeGroups:         map[string]*ekstypes.Nodegroup{},
		addons:             map[string]*ekstypes.Addon{},
		deletingNodeGroups: map[string]int{},
		roles:              map[string]string{},
		rolePolicy:         map[string]string{},
		attached:           map[string][]string{},
		instanceProfiles:   map[string][]string{},
		oidc:               map[string]string{},
		vpcs:               map[string]*ec2types.Vpc{},
		subnets:            map[string]*ec2types.Subnet{},
		igws:               map[string]*ec2types.InternetGateway{},
		routeTables:        map[string]*ec2types.RouteTable{},
		securityGroups:     map[string]*ec2types.SecurityGroup{},
		vpcDNS:             map[string]*vpcDNS{},
	}
}

// vpcDNS models the two VPC attributes EKS needs. A new VPC has DNS support
// on and DNS hostnames off, as in AWS.
type vpcDNS struct{ support, hostnames bool }

func (f *fakeAWS) record(name string) { f.calls = append(f.calls, name) }

func (f *fakeAWS) called(names ...string) bool {
	for _, call := range f.calls {
		for _, name := range names {
			if call == name {
				return true
			}
		}
	}
	return false
}

// mutatingCalls is every call that changes cloud state.
var mutatingCalls = []string{
	"CreateCluster", "UpdateClusterConfig", "DeleteCluster",
	"CreateNodegroup", "UpdateNodegroupConfig", "DeleteNodegroup",
	"CreateRole", "DeleteRole", "AttachRolePolicy", "DetachRolePolicy",
	"RemoveRoleFromInstanceProfile",
	"UpdateAssumeRolePolicy", "CreateOpenIDConnectProvider",
	"CreateAddon", "UpdateAddon", "CreatePodIdentityAssociation", "DeletePodIdentityAssociation",
	"PutRolePolicy", "DeleteRolePolicy",
	"AuthorizeSecurityGroupEgress",
	"CreateVpc", "ModifyVpcAttribute", "CreateSubnet", "ModifySubnetAttribute", "CreateTags",
	"CreateInternetGateway", "AttachInternetGateway",
	"CreateRouteTable", "CreateRoute", "AssociateRouteTable",
}

func (f *fakeAWS) assertNoMutations(t *testing.T) {
	t.Helper()
	for _, call := range f.calls {
		for _, mutator := range mutatingCalls {
			if call == mutator {
				t.Errorf("expected no cloud changes, but %s was called", call)
			}
		}
	}
}

func (f *fakeAWS) clients() *Clients {
	return &Clients{
		eks: f, iam: f, ec2: f, sts: f, logger: slog.Default(),
		nodePools: func(*rest.Config) (nodePoolAPI, error) { return &f.kube, nil },
	}
}

// PresignGetCallerIdentityURL fakes stsPresignAPI without ever contacting
// AWS: RESTConfig only cares that a token was minted for the right cluster.
func (f *fakeAWS) PresignGetCallerIdentityURL(_ context.Context, clusterName string) (string, error) {
	f.record("PresignGetCallerIdentity")
	return "https://sts.amazonaws.com/?Action=GetCallerIdentity&x-k8s-aws-id=" + clusterName, nil
}

// --- EKS ---

func (f *fakeAWS) DescribeCluster(context.Context, *eks.DescribeClusterInput, ...func(*eks.Options)) (*eks.DescribeClusterOutput, error) {
	f.record("DescribeCluster")
	if f.cluster == nil {
		return nil, &ekstypes.ResourceNotFoundException{}
	}
	return &eks.DescribeClusterOutput{Cluster: f.cluster}, nil
}

func (f *fakeAWS) CreateCluster(_ context.Context, in *eks.CreateClusterInput, _ ...func(*eks.Options)) (*eks.CreateClusterOutput, error) {
	f.record("CreateCluster")
	f.lastCreateCluster = in
	f.cluster = &ekstypes.Cluster{
		Name:    in.Name,
		Status:  ekstypes.ClusterStatusCreating,
		Version: in.Version,
		ResourcesVpcConfig: &ekstypes.VpcConfigResponse{
			SubnetIds:             in.ResourcesVpcConfig.SubnetIds,
			EndpointPublicAccess:  aws.ToBool(in.ResourcesVpcConfig.EndpointPublicAccess),
			EndpointPrivateAccess: aws.ToBool(in.ResourcesVpcConfig.EndpointPrivateAccess),
			PublicAccessCidrs:     in.ResourcesVpcConfig.PublicAccessCidrs,
		},
	}
	return &eks.CreateClusterOutput{}, nil
}

func (f *fakeAWS) UpdateClusterConfig(_ context.Context, in *eks.UpdateClusterConfigInput, _ ...func(*eks.Options)) (*eks.UpdateClusterConfigOutput, error) {
	f.record("UpdateClusterConfig")
	f.lastUpdateConfig = in
	f.cluster.ResourcesVpcConfig.EndpointPublicAccess = aws.ToBool(in.ResourcesVpcConfig.EndpointPublicAccess)
	f.cluster.ResourcesVpcConfig.PublicAccessCidrs = in.ResourcesVpcConfig.PublicAccessCidrs
	f.cluster.Status = ekstypes.ClusterStatusUpdating
	return &eks.UpdateClusterConfigOutput{Update: &ekstypes.Update{Id: aws.String("update-1")}}, nil
}

// DescribeUpdate reports one in-progress poll, then f.updateStatus (successful
// by default), at which point the cluster is active again.
func (f *fakeAWS) DescribeUpdate(context.Context, *eks.DescribeUpdateInput, ...func(*eks.Options)) (*eks.DescribeUpdateOutput, error) {
	f.record("DescribeUpdate")
	f.updatePolls++
	if f.updatePolls == 1 {
		return &eks.DescribeUpdateOutput{Update: &ekstypes.Update{Status: ekstypes.UpdateStatusInProgress}}, nil
	}
	f.updatePolls = 0
	f.cluster.Status = ekstypes.ClusterStatusActive
	status := f.updateStatus
	if status == "" {
		status = ekstypes.UpdateStatusSuccessful
	}
	return &eks.DescribeUpdateOutput{Update: &ekstypes.Update{
		Status: status, Errors: []ekstypes.ErrorDetail{{ErrorMessage: aws.String("fake reason")}},
	}}, nil
}

func (f *fakeAWS) DeleteCluster(context.Context, *eks.DeleteClusterInput, ...func(*eks.Options)) (*eks.DeleteClusterOutput, error) {
	f.record("DeleteCluster")
	if f.cluster == nil {
		return nil, &ekstypes.ResourceNotFoundException{}
	}
	f.cluster = nil
	return &eks.DeleteClusterOutput{}, nil
}

func (f *fakeAWS) ListNodegroups(context.Context, *eks.ListNodegroupsInput, ...func(*eks.Options)) (*eks.ListNodegroupsOutput, error) {
	f.record("ListNodegroups")
	if f.cluster == nil {
		return nil, &ekstypes.ResourceNotFoundException{}
	}

	names := make([]string, 0, len(f.nodeGroups))
	for name := range f.nodeGroups {
		names = append(names, name)
	}

	// Age any in-flight deletions by one poll, dropping those that have drained.
	for name, remaining := range f.deletingNodeGroups {
		if remaining <= 1 {
			delete(f.deletingNodeGroups, name)
			delete(f.nodeGroups, name)
			continue
		}
		f.deletingNodeGroups[name] = remaining - 1
	}
	return &eks.ListNodegroupsOutput{Nodegroups: names}, nil
}

func (f *fakeAWS) DescribeNodegroup(_ context.Context, in *eks.DescribeNodegroupInput, _ ...func(*eks.Options)) (*eks.DescribeNodegroupOutput, error) {
	f.record("DescribeNodegroup")
	ng, ok := f.nodeGroups[aws.ToString(in.NodegroupName)]
	if !ok {
		return nil, &ekstypes.ResourceNotFoundException{}
	}
	return &eks.DescribeNodegroupOutput{Nodegroup: ng}, nil
}

func (f *fakeAWS) CreateNodegroup(_ context.Context, in *eks.CreateNodegroupInput, _ ...func(*eks.Options)) (*eks.CreateNodegroupOutput, error) {
	f.record("CreateNodegroup")
	if f.onCreateNodegroup != nil {
		f.onCreateNodegroup(in)
	}
	f.nodeGroups[aws.ToString(in.NodegroupName)] = &ekstypes.Nodegroup{
		NodegroupName: in.NodegroupName,
		InstanceTypes: in.InstanceTypes,
		ScalingConfig: in.ScalingConfig,
		Labels:        in.Labels,
		CapacityType:  in.CapacityType,
	}
	return &eks.CreateNodegroupOutput{}, nil
}

func (f *fakeAWS) UpdateNodegroupConfig(_ context.Context, in *eks.UpdateNodegroupConfigInput, _ ...func(*eks.Options)) (*eks.UpdateNodegroupConfigOutput, error) {
	f.record("UpdateNodegroupConfig")
	f.nodeGroups[aws.ToString(in.NodegroupName)].ScalingConfig = in.ScalingConfig
	return &eks.UpdateNodegroupConfigOutput{}, nil
}

func (f *fakeAWS) DeleteNodegroup(_ context.Context, in *eks.DeleteNodegroupInput, _ ...func(*eks.Options)) (*eks.DeleteNodegroupOutput, error) {
	f.record("DeleteNodegroup")
	name := aws.ToString(in.NodegroupName)
	if f.nodeGroupDeletePolls > 0 {
		f.deletingNodeGroups[name] = f.nodeGroupDeletePolls
		return &eks.DeleteNodegroupOutput{}, nil
	}
	delete(f.nodeGroups, name)
	return &eks.DeleteNodegroupOutput{}, nil
}

func (f *fakeAWS) DescribeAddon(_ context.Context, in *eks.DescribeAddonInput, _ ...func(*eks.Options)) (*eks.DescribeAddonOutput, error) {
	f.record("DescribeAddon")
	a, ok := f.addons[aws.ToString(in.AddonName)]
	if !ok {
		return nil, &ekstypes.ResourceNotFoundException{}
	}
	return &eks.DescribeAddonOutput{Addon: a}, nil
}

func (f *fakeAWS) CreateAddon(_ context.Context, in *eks.CreateAddonInput, _ ...func(*eks.Options)) (*eks.CreateAddonOutput, error) {
	f.record("CreateAddon")
	name := aws.ToString(in.AddonName)
	if _, ok := f.addons[name]; ok {
		return nil, &ekstypes.ResourceInUseException{}
	}
	a := &ekstypes.Addon{
		AddonName:             in.AddonName,
		ServiceAccountRoleArn: in.ServiceAccountRoleArn,
		ConfigurationValues:   in.ConfigurationValues,
	}
	for _, pi := range in.PodIdentityAssociations {
		a.PodIdentityAssociations = append(a.PodIdentityAssociations, "association/"+aws.ToString(pi.ServiceAccount))
		f.podIdentities = append(f.podIdentities, ekstypes.PodIdentityAssociation{
			Namespace: aws.String("kube-system"), ServiceAccount: pi.ServiceAccount, RoleArn: pi.RoleArn,
		})
	}
	f.addons[name] = a
	return &eks.CreateAddonOutput{Addon: a}, nil
}

func (f *fakeAWS) UpdateAddon(_ context.Context, in *eks.UpdateAddonInput, _ ...func(*eks.Options)) (*eks.UpdateAddonOutput, error) {
	f.record("UpdateAddon")
	name := aws.ToString(in.AddonName)
	a, ok := f.addons[name]
	if !ok {
		return nil, &ekstypes.ResourceNotFoundException{}
	}
	// Like EKS, an update leaves any field it does not name as it was.
	if in.ServiceAccountRoleArn != nil {
		a.ServiceAccountRoleArn = in.ServiceAccountRoleArn
	}
	if in.ConfigurationValues != nil {
		a.ConfigurationValues = in.ConfigurationValues
	}
	for _, pi := range in.PodIdentityAssociations {
		a.PodIdentityAssociations = append(a.PodIdentityAssociations, "association/"+aws.ToString(pi.ServiceAccount))
	}
	return &eks.UpdateAddonOutput{}, nil
}

// --- IAM ---

func (f *fakeAWS) GetRole(_ context.Context, in *iam.GetRoleInput, _ ...func(*iam.Options)) (*iam.GetRoleOutput, error) {
	f.record("GetRole")
	arn, ok := f.roles[aws.ToString(in.RoleName)]
	if !ok {
		return nil, &iamtypes.NoSuchEntityException{}
	}
	return &iam.GetRoleOutput{Role: &iamtypes.Role{RoleName: in.RoleName, Arn: aws.String(arn)}}, nil
}

func (f *fakeAWS) CreateRole(_ context.Context, in *iam.CreateRoleInput, _ ...func(*iam.Options)) (*iam.CreateRoleOutput, error) {
	f.record("CreateRole")

	name := aws.ToString(in.RoleName)
	arn := "arn:aws:iam::123456789012:role/" + name
	f.roles[name] = arn
	f.rolePolicy[name] = aws.ToString(in.AssumeRolePolicyDocument)

	return &iam.CreateRoleOutput{Role: &iamtypes.Role{RoleName: in.RoleName, Arn: aws.String(arn)}}, nil
}

func (f *fakeAWS) DeleteRole(_ context.Context, in *iam.DeleteRoleInput, _ ...func(*iam.Options)) (*iam.DeleteRoleOutput, error) {
	f.record("DeleteRole")

	name := aws.ToString(in.RoleName)
	if _, ok := f.roles[name]; !ok {
		return nil, &iamtypes.NoSuchEntityException{}
	}
	delete(f.roles, name)
	return &iam.DeleteRoleOutput{}, nil
}

func (f *fakeAWS) UpdateAssumeRolePolicy(_ context.Context, in *iam.UpdateAssumeRolePolicyInput, _ ...func(*iam.Options)) (*iam.UpdateAssumeRolePolicyOutput, error) {
	f.record("UpdateAssumeRolePolicy")
	f.rolePolicy[aws.ToString(in.RoleName)] = aws.ToString(in.PolicyDocument)
	return &iam.UpdateAssumeRolePolicyOutput{}, nil
}

func (f *fakeAWS) AttachRolePolicy(_ context.Context, in *iam.AttachRolePolicyInput, _ ...func(*iam.Options)) (*iam.AttachRolePolicyOutput, error) {
	f.record("AttachRolePolicy")

	name := aws.ToString(in.RoleName)
	f.attached[name] = append(f.attached[name], aws.ToString(in.PolicyArn))
	return &iam.AttachRolePolicyOutput{}, nil
}

func (f *fakeAWS) ListAttachedRolePolicies(_ context.Context, in *iam.ListAttachedRolePoliciesInput, _ ...func(*iam.Options)) (*iam.ListAttachedRolePoliciesOutput, error) {
	f.record("ListAttachedRolePolicies")

	name := aws.ToString(in.RoleName)
	if _, ok := f.roles[name]; !ok {
		return nil, &iamtypes.NoSuchEntityException{}
	}

	var out []iamtypes.AttachedPolicy
	for _, arn := range f.attached[name] {
		out = append(out, iamtypes.AttachedPolicy{PolicyArn: aws.String(arn)})
	}
	return &iam.ListAttachedRolePoliciesOutput{AttachedPolicies: out}, nil
}

func (f *fakeAWS) DetachRolePolicy(_ context.Context, in *iam.DetachRolePolicyInput, _ ...func(*iam.Options)) (*iam.DetachRolePolicyOutput, error) {
	f.record("DetachRolePolicy")

	name := aws.ToString(in.RoleName)
	remaining := f.attached[name][:0]
	for _, arn := range f.attached[name] {
		if arn != aws.ToString(in.PolicyArn) {
			remaining = append(remaining, arn)
		}
	}
	f.attached[name] = remaining
	return &iam.DetachRolePolicyOutput{}, nil
}

// simulateAutoModeInstanceProfile models EKS Auto Mode's own behavior of
// creating an instance profile for the node role and attaching it —
// something kubespin never calls CreateInstanceProfile for itself, but must
// still detach during delete.
func (f *fakeAWS) simulateAutoModeInstanceProfile(roleName, profileName string) {
	f.instanceProfiles[roleName] = append(f.instanceProfiles[roleName], profileName)
}

func (f *fakeAWS) ListInstanceProfilesForRole(_ context.Context, in *iam.ListInstanceProfilesForRoleInput, _ ...func(*iam.Options)) (*iam.ListInstanceProfilesForRoleOutput, error) {
	f.record("ListInstanceProfilesForRole")

	name := aws.ToString(in.RoleName)
	if _, ok := f.roles[name]; !ok {
		return nil, &iamtypes.NoSuchEntityException{}
	}

	var out []iamtypes.InstanceProfile
	for _, profile := range f.instanceProfiles[name] {
		out = append(out, iamtypes.InstanceProfile{InstanceProfileName: aws.String(profile)})
	}
	return &iam.ListInstanceProfilesForRoleOutput{InstanceProfiles: out}, nil
}

func (f *fakeAWS) RemoveRoleFromInstanceProfile(_ context.Context, in *iam.RemoveRoleFromInstanceProfileInput, _ ...func(*iam.Options)) (*iam.RemoveRoleFromInstanceProfileOutput, error) {
	f.record("RemoveRoleFromInstanceProfile")

	name := aws.ToString(in.RoleName)
	remaining := f.instanceProfiles[name][:0]
	for _, profile := range f.instanceProfiles[name] {
		if profile != aws.ToString(in.InstanceProfileName) {
			remaining = append(remaining, profile)
		}
	}
	f.instanceProfiles[name] = remaining
	return &iam.RemoveRoleFromInstanceProfileOutput{}, nil
}

func (f *fakeAWS) ListOpenIDConnectProviders(context.Context, *iam.ListOpenIDConnectProvidersInput, ...func(*iam.Options)) (*iam.ListOpenIDConnectProvidersOutput, error) {
	f.record("ListOpenIDConnectProviders")

	var out []iamtypes.OpenIDConnectProviderListEntry
	for arn := range f.oidc {
		out = append(out, iamtypes.OpenIDConnectProviderListEntry{Arn: aws.String(arn)})
	}
	return &iam.ListOpenIDConnectProvidersOutput{OpenIDConnectProviderList: out}, nil
}

func (f *fakeAWS) GetOpenIDConnectProvider(_ context.Context, in *iam.GetOpenIDConnectProviderInput, _ ...func(*iam.Options)) (*iam.GetOpenIDConnectProviderOutput, error) {
	f.record("GetOpenIDConnectProvider")

	host, ok := f.oidc[aws.ToString(in.OpenIDConnectProviderArn)]
	if !ok {
		return nil, &iamtypes.NoSuchEntityException{}
	}
	return &iam.GetOpenIDConnectProviderOutput{Url: aws.String(host)}, nil
}

func (f *fakeAWS) CreateOpenIDConnectProvider(_ context.Context, in *iam.CreateOpenIDConnectProviderInput, _ ...func(*iam.Options)) (*iam.CreateOpenIDConnectProviderOutput, error) {
	f.record("CreateOpenIDConnectProvider")

	host := strings.TrimPrefix(aws.ToString(in.Url), "https://")
	arn := "arn:aws:iam::123456789012:oidc-provider/" + host
	f.oidc[arn] = host

	return &iam.CreateOpenIDConnectProviderOutput{OpenIDConnectProviderArn: aws.String(arn)}, nil
}

func (f *fakeAWS) DeleteOpenIDConnectProvider(_ context.Context, in *iam.DeleteOpenIDConnectProviderInput, _ ...func(*iam.Options)) (*iam.DeleteOpenIDConnectProviderOutput, error) {
	f.record("DeleteOpenIDConnectProvider")

	arn := aws.ToString(in.OpenIDConnectProviderArn)
	if _, ok := f.oidc[arn]; !ok {
		return nil, &iamtypes.NoSuchEntityException{}
	}
	delete(f.oidc, arn)
	return &iam.DeleteOpenIDConnectProviderOutput{}, nil
}

// --- EC2 ---

func (f *fakeAWS) DescribeSecurityGroupRules(context.Context, *ec2.DescribeSecurityGroupRulesInput, ...func(*ec2.Options)) (*ec2.DescribeSecurityGroupRulesOutput, error) {
	f.record("DescribeSecurityGroupRules")
	return &ec2.DescribeSecurityGroupRulesOutput{SecurityGroupRules: f.sgRules}, nil
}

func (f *fakeAWS) AuthorizeSecurityGroupEgress(_ context.Context, in *ec2.AuthorizeSecurityGroupEgressInput, _ ...func(*ec2.Options)) (*ec2.AuthorizeSecurityGroupEgressOutput, error) {
	f.record("AuthorizeSecurityGroupEgress")

	for _, perm := range in.IpPermissions {
		for _, r := range perm.IpRanges {
			f.sgRules = append(f.sgRules, ec2types.SecurityGroupRule{
				IsEgress:   aws.Bool(true),
				IpProtocol: perm.IpProtocol,
				FromPort:   perm.FromPort,
				ToPort:     perm.ToPort,
				CidrIpv4:   r.CidrIp,
			})
		}
	}
	return &ec2.AuthorizeSecurityGroupEgressOutput{}, nil
}

// --- VPC / subnets / IGW / route tables ---

func (f *fakeAWS) newID(prefix string) string {
	f.nextResource++
	return fmt.Sprintf("%s-%d", prefix, f.nextResource)
}

func tagsMatch(tags []ec2types.Tag, filters []ec2types.Filter) bool {
	for _, filt := range filters {
		name := aws.ToString(filt.Name)
		key, ok := strings.CutPrefix(name, "tag:")
		if !ok {
			continue
		}
		var found bool
		for _, t := range tags {
			if aws.ToString(t.Key) == key && slices.Contains(filt.Values, aws.ToString(t.Value)) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func (f *fakeAWS) DescribeVpcs(_ context.Context, in *ec2.DescribeVpcsInput, _ ...func(*ec2.Options)) (*ec2.DescribeVpcsOutput, error) {
	f.record("DescribeVpcs")
	var out []ec2types.Vpc
	for _, v := range f.vpcs {
		if tagsMatch(v.Tags, in.Filters) {
			out = append(out, *v)
		}
	}
	return &ec2.DescribeVpcsOutput{Vpcs: out}, nil
}

func (f *fakeAWS) CreateVpc(_ context.Context, in *ec2.CreateVpcInput, _ ...func(*ec2.Options)) (*ec2.CreateVpcOutput, error) {
	f.record("CreateVpc")
	id := f.newID("vpc")
	v := &ec2types.Vpc{VpcId: aws.String(id), CidrBlock: in.CidrBlock, State: ec2types.VpcStateAvailable}
	for _, spec := range in.TagSpecifications {
		v.Tags = append(v.Tags, spec.Tags...)
	}
	f.vpcs[id] = v
	f.vpcDNS[id] = &vpcDNS{support: true}
	return &ec2.CreateVpcOutput{Vpc: v}, nil
}

func (f *fakeAWS) DescribeVpcAttribute(_ context.Context, in *ec2.DescribeVpcAttributeInput, _ ...func(*ec2.Options)) (*ec2.DescribeVpcAttributeOutput, error) {
	f.record("DescribeVpcAttribute")
	dns, ok := f.vpcDNS[aws.ToString(in.VpcId)]
	if !ok {
		return nil, fmt.Errorf("InvalidVpcID.NotFound: %s", aws.ToString(in.VpcId))
	}
	out := &ec2.DescribeVpcAttributeOutput{VpcId: in.VpcId}
	switch in.Attribute {
	case ec2types.VpcAttributeNameEnableDnsSupport:
		out.EnableDnsSupport = &ec2types.AttributeBooleanValue{Value: aws.Bool(dns.support)}
	case ec2types.VpcAttributeNameEnableDnsHostnames:
		out.EnableDnsHostnames = &ec2types.AttributeBooleanValue{Value: aws.Bool(dns.hostnames)}
	}
	return out, nil
}

func (f *fakeAWS) ModifyVpcAttribute(_ context.Context, in *ec2.ModifyVpcAttributeInput, _ ...func(*ec2.Options)) (*ec2.ModifyVpcAttributeOutput, error) {
	f.record("ModifyVpcAttribute")
	dns, ok := f.vpcDNS[aws.ToString(in.VpcId)]
	if !ok {
		return nil, fmt.Errorf("InvalidVpcID.NotFound: %s", aws.ToString(in.VpcId))
	}
	if in.EnableDnsSupport != nil {
		dns.support = aws.ToBool(in.EnableDnsSupport.Value)
	}
	if in.EnableDnsHostnames != nil {
		dns.hostnames = aws.ToBool(in.EnableDnsHostnames.Value)
	}
	return &ec2.ModifyVpcAttributeOutput{}, nil
}

// DescribeAvailabilityZones lists an opted-in Local Zone alongside the
// region's own zones, as AWS does, and honours a zone-type filter.
func (f *fakeAWS) DescribeAvailabilityZones(_ context.Context, in *ec2.DescribeAvailabilityZonesInput, _ ...func(*ec2.Options)) (*ec2.DescribeAvailabilityZonesOutput, error) {
	f.record("DescribeAvailabilityZones")
	all := []ec2types.AvailabilityZone{
		{ZoneName: aws.String("us-east-1-bos-1a"), ZoneType: aws.String("local-zone"), State: ec2types.AvailabilityZoneStateAvailable},
		{ZoneName: aws.String("us-east-1a"), ZoneType: aws.String("availability-zone"), State: ec2types.AvailabilityZoneStateAvailable},
		{ZoneName: aws.String("us-east-1b"), ZoneType: aws.String("availability-zone"), State: ec2types.AvailabilityZoneStateAvailable},
		{ZoneName: aws.String("us-east-1c"), ZoneType: aws.String("availability-zone"), State: ec2types.AvailabilityZoneStateAvailable},
	}
	var out []ec2types.AvailabilityZone
	for _, az := range all {
		keep := true
		for _, filt := range in.Filters {
			if aws.ToString(filt.Name) == "zone-type" && !slices.Contains(filt.Values, aws.ToString(az.ZoneType)) {
				keep = false
			}
		}
		if keep {
			out = append(out, az)
		}
	}
	return &ec2.DescribeAvailabilityZonesOutput{AvailabilityZones: out}, nil
}

func (f *fakeAWS) DescribeSubnets(_ context.Context, in *ec2.DescribeSubnetsInput, _ ...func(*ec2.Options)) (*ec2.DescribeSubnetsOutput, error) {
	f.record("DescribeSubnets")
	var out []ec2types.Subnet
	for id, s := range f.subnets {
		if len(in.SubnetIds) > 0 && !slices.Contains(in.SubnetIds, id) {
			continue
		}
		if tagsMatch(s.Tags, in.Filters) {
			out = append(out, *s)
		}
	}
	return &ec2.DescribeSubnetsOutput{Subnets: out}, nil
}

func (f *fakeAWS) CreateSubnet(_ context.Context, in *ec2.CreateSubnetInput, _ ...func(*ec2.Options)) (*ec2.CreateSubnetOutput, error) {
	f.record("CreateSubnet")
	id := f.newID("subnet")
	s := &ec2types.Subnet{
		SubnetId:         aws.String(id),
		VpcId:            in.VpcId,
		CidrBlock:        in.CidrBlock,
		AvailabilityZone: in.AvailabilityZone,
	}
	for _, spec := range in.TagSpecifications {
		s.Tags = append(s.Tags, spec.Tags...)
	}
	f.subnets[id] = s
	return &ec2.CreateSubnetOutput{Subnet: s}, nil
}

func (f *fakeAWS) ModifySubnetAttribute(_ context.Context, in *ec2.ModifySubnetAttributeInput, _ ...func(*ec2.Options)) (*ec2.ModifySubnetAttributeOutput, error) {
	f.record("ModifySubnetAttribute")
	if s, ok := f.subnets[aws.ToString(in.SubnetId)]; ok && in.MapPublicIpOnLaunch != nil {
		s.MapPublicIpOnLaunch = in.MapPublicIpOnLaunch.Value
	}
	return &ec2.ModifySubnetAttributeOutput{}, nil
}

func (f *fakeAWS) CreateTags(_ context.Context, in *ec2.CreateTagsInput, _ ...func(*ec2.Options)) (*ec2.CreateTagsOutput, error) {
	f.record("CreateTags")
	for _, id := range in.Resources {
		f.subnets[id].Tags = append(f.subnets[id].Tags, in.Tags...)
	}
	return &ec2.CreateTagsOutput{}, nil
}

func (f *fakeAWS) DescribeInternetGateways(_ context.Context, in *ec2.DescribeInternetGatewaysInput, _ ...func(*ec2.Options)) (*ec2.DescribeInternetGatewaysOutput, error) {
	f.record("DescribeInternetGateways")
	var out []ec2types.InternetGateway
	for _, igw := range f.igws {
		if tagsMatch(igw.Tags, in.Filters) {
			out = append(out, *igw)
		}
	}
	return &ec2.DescribeInternetGatewaysOutput{InternetGateways: out}, nil
}

func (f *fakeAWS) CreateInternetGateway(_ context.Context, in *ec2.CreateInternetGatewayInput, _ ...func(*ec2.Options)) (*ec2.CreateInternetGatewayOutput, error) {
	f.record("CreateInternetGateway")
	id := f.newID("igw")
	igw := &ec2types.InternetGateway{InternetGatewayId: aws.String(id)}
	for _, spec := range in.TagSpecifications {
		igw.Tags = append(igw.Tags, spec.Tags...)
	}
	f.igws[id] = igw
	return &ec2.CreateInternetGatewayOutput{InternetGateway: igw}, nil
}

func (f *fakeAWS) AttachInternetGateway(_ context.Context, in *ec2.AttachInternetGatewayInput, _ ...func(*ec2.Options)) (*ec2.AttachInternetGatewayOutput, error) {
	f.record("AttachInternetGateway")
	igw, ok := f.igws[aws.ToString(in.InternetGatewayId)]
	if !ok {
		return nil, fmt.Errorf("InvalidInternetGatewayID.NotFound: %s", aws.ToString(in.InternetGatewayId))
	}
	igw.Attachments = append(igw.Attachments, ec2types.InternetGatewayAttachment{VpcId: in.VpcId})
	return &ec2.AttachInternetGatewayOutput{}, nil
}

func (f *fakeAWS) DescribeRouteTables(_ context.Context, in *ec2.DescribeRouteTablesInput, _ ...func(*ec2.Options)) (*ec2.DescribeRouteTablesOutput, error) {
	f.record("DescribeRouteTables")
	var out []ec2types.RouteTable
	for _, rt := range f.routeTables {
		if tagsMatch(rt.Tags, in.Filters) {
			out = append(out, *rt)
		}
	}
	return &ec2.DescribeRouteTablesOutput{RouteTables: out}, nil
}

func (f *fakeAWS) CreateRouteTable(_ context.Context, in *ec2.CreateRouteTableInput, _ ...func(*ec2.Options)) (*ec2.CreateRouteTableOutput, error) {
	f.record("CreateRouteTable")
	id := f.newID("rtb")
	rt := &ec2types.RouteTable{RouteTableId: aws.String(id), VpcId: in.VpcId}
	for _, spec := range in.TagSpecifications {
		rt.Tags = append(rt.Tags, spec.Tags...)
	}
	f.routeTables[id] = rt
	return &ec2.CreateRouteTableOutput{RouteTable: rt}, nil
}

func (f *fakeAWS) CreateRoute(_ context.Context, in *ec2.CreateRouteInput, _ ...func(*ec2.Options)) (*ec2.CreateRouteOutput, error) {
	f.record("CreateRoute")
	rt, ok := f.routeTables[aws.ToString(in.RouteTableId)]
	if !ok {
		return nil, fmt.Errorf("InvalidRouteTableID.NotFound: %s", aws.ToString(in.RouteTableId))
	}
	rt.Routes = append(rt.Routes, ec2types.Route{
		DestinationCidrBlock: in.DestinationCidrBlock,
		GatewayId:            in.GatewayId,
	})
	return &ec2.CreateRouteOutput{Return: aws.Bool(true)}, nil
}

func (f *fakeAWS) AssociateRouteTable(_ context.Context, in *ec2.AssociateRouteTableInput, _ ...func(*ec2.Options)) (*ec2.AssociateRouteTableOutput, error) {
	f.record("AssociateRouteTable")
	rt, ok := f.routeTables[aws.ToString(in.RouteTableId)]
	if !ok {
		return nil, fmt.Errorf("InvalidRouteTableID.NotFound: %s", aws.ToString(in.RouteTableId))
	}
	assocID := f.newID("rtbassoc")
	rt.Associations = append(rt.Associations, ec2types.RouteTableAssociation{
		RouteTableAssociationId: aws.String(assocID),
		RouteTableId:            in.RouteTableId,
		SubnetId:                in.SubnetId,
	})
	return &ec2.AssociateRouteTableOutput{AssociationId: aws.String(assocID)}, nil
}

func (f *fakeAWS) DescribeSecurityGroups(_ context.Context, in *ec2.DescribeSecurityGroupsInput, _ ...func(*ec2.Options)) (*ec2.DescribeSecurityGroupsOutput, error) {
	f.record("DescribeSecurityGroups")
	var out []ec2types.SecurityGroup
	for _, sg := range f.securityGroups {
		if vpcFilterMatch(sg, in.Filters) {
			out = append(out, *sg)
		}
	}
	return &ec2.DescribeSecurityGroupsOutput{SecurityGroups: out}, nil
}

// vpcFilterMatch reports whether sg matches every "vpc-id" filter given —
// the only filter DeleteNetwork's DescribeSecurityGroups call uses.
func vpcFilterMatch(sg *ec2types.SecurityGroup, filters []ec2types.Filter) bool {
	for _, filt := range filters {
		if aws.ToString(filt.Name) == "vpc-id" && !slices.Contains(filt.Values, aws.ToString(sg.VpcId)) {
			return false
		}
	}
	return true
}

func (f *fakeAWS) DeleteSecurityGroup(_ context.Context, in *ec2.DeleteSecurityGroupInput, _ ...func(*ec2.Options)) (*ec2.DeleteSecurityGroupOutput, error) {
	f.record("DeleteSecurityGroup")
	delete(f.securityGroups, aws.ToString(in.GroupId))
	return &ec2.DeleteSecurityGroupOutput{}, nil
}

func (f *fakeAWS) DetachInternetGateway(_ context.Context, in *ec2.DetachInternetGatewayInput, _ ...func(*ec2.Options)) (*ec2.DetachInternetGatewayOutput, error) {
	f.record("DetachInternetGateway")
	if igw, ok := f.igws[aws.ToString(in.InternetGatewayId)]; ok {
		igw.Attachments = nil
	}
	return &ec2.DetachInternetGatewayOutput{}, nil
}

func (f *fakeAWS) DeleteInternetGateway(_ context.Context, in *ec2.DeleteInternetGatewayInput, _ ...func(*ec2.Options)) (*ec2.DeleteInternetGatewayOutput, error) {
	f.record("DeleteInternetGateway")
	delete(f.igws, aws.ToString(in.InternetGatewayId))
	return &ec2.DeleteInternetGatewayOutput{}, nil
}

func (f *fakeAWS) DeleteSubnet(_ context.Context, in *ec2.DeleteSubnetInput, _ ...func(*ec2.Options)) (*ec2.DeleteSubnetOutput, error) {
	f.record("DeleteSubnet")
	delete(f.subnets, aws.ToString(in.SubnetId))
	return &ec2.DeleteSubnetOutput{}, nil
}

func (f *fakeAWS) DeleteRouteTable(_ context.Context, in *ec2.DeleteRouteTableInput, _ ...func(*ec2.Options)) (*ec2.DeleteRouteTableOutput, error) {
	f.record("DeleteRouteTable")
	delete(f.routeTables, aws.ToString(in.RouteTableId))
	return &ec2.DeleteRouteTableOutput{}, nil
}

func (f *fakeAWS) DeleteVpc(_ context.Context, in *ec2.DeleteVpcInput, _ ...func(*ec2.Options)) (*ec2.DeleteVpcOutput, error) {
	f.record("DeleteVpc")
	if f.deleteVPCDependencyErrors > 0 {
		f.deleteVPCDependencyErrors--
		return nil, &smithy.GenericAPIError{Code: "DependencyViolation", Message: "has dependencies and cannot be deleted"}
	}
	delete(f.vpcs, aws.ToString(in.VpcId))
	return &ec2.DeleteVpcOutput{}, nil
}

// --- helpers ---

const testIssuer = "https://oidc.eks.us-east-1.amazonaws.com/id/EXAMPLED539D4633E53DE1B716D3041E"

func testSpec() core.ClusterSpec {
	return core.ClusterSpec{
		ID:       "team-payments-prod",
		Provider: core.ProviderAWS,
		Region:   "us-east-1",
		Access:   core.AccessPrivate,
		Subnets:  []string{"subnet-aaa", "subnet-bbb"},
		NodePools: []core.NodePool{{
			Name: "default", InstanceType: "m6i.large", MinSize: 1, MaxSize: 5, DesiredSize: 3,
		}},
		Size: core.SizeSmall,
	}
}

// activeCluster puts the fake into the state a successfully created cluster
// leaves behind.
func (f *fakeAWS) activeCluster(spec core.ClusterSpec) {
	f.cluster = &ekstypes.Cluster{
		Name:     aws.String(spec.ID.String()),
		Status:   ekstypes.ClusterStatusActive,
		Endpoint: aws.String("https://example.eks.amazonaws.com"),
		Identity: &ekstypes.Identity{Oidc: &ekstypes.OIDC{Issuer: aws.String(testIssuer)}},
		CertificateAuthority: &ekstypes.Certificate{
			Data: aws.String(base64.StdEncoding.EncodeToString([]byte("fake-ca-cert"))),
		},
		ResourcesVpcConfig: &ekstypes.VpcConfigResponse{
			SubnetIds:              spec.Subnets,
			EndpointPublicAccess:   spec.Access == core.AccessPublic,
			EndpointPrivateAccess:  true,
			ClusterSecurityGroupId: aws.String("sg-cluster"),
		},
	}
	if spec.Autopilot {
		f.cluster.ComputeConfig = &ekstypes.ComputeConfigResponse{Enabled: aws.Bool(true)}
	}
}

// withNodePool registers a node group matching the given pool.
func (f *fakeAWS) withNodePool(spec core.ClusterSpec, pool core.NodePool) {
	f.nodeGroups[names{spec}.nodeGroup(pool.Name)] = &ekstypes.Nodegroup{
		NodegroupName: aws.String(names{spec}.nodeGroup(pool.Name)),
		InstanceTypes: []string{pool.InstanceType},
		ScalingConfig: &ekstypes.NodegroupScalingConfig{
			MinSize:     aws.Int32(pool.MinSize),
			MaxSize:     aws.Int32(pool.MaxSize),
			DesiredSize: aws.Int32(pool.DesiredSize),
		},
	}
}

func (f *fakeAWS) DescribeInstanceTypes(context.Context, *ec2.DescribeInstanceTypesInput, ...func(*ec2.Options)) (*ec2.DescribeInstanceTypesOutput, error) {
	f.record("DescribeInstanceTypes")
	return &ec2.DescribeInstanceTypesOutput{InstanceTypes: f.instanceTypes}, nil
}

func (f *fakeAWS) DescribeInstanceTypeOfferings(_ context.Context, in *ec2.DescribeInstanceTypeOfferingsInput, _ ...func(*ec2.Options)) (*ec2.DescribeInstanceTypeOfferingsOutput, error) {
	f.record("DescribeInstanceTypeOfferings")
	var locations, types []string
	for _, flt := range in.Filters {
		switch aws.ToString(flt.Name) {
		case "location":
			locations = flt.Values
		case "instance-type":
			types = flt.Values
		}
	}
	var out []ec2types.InstanceTypeOffering
	for _, o := range f.offerings {
		if slices.Contains(locations, aws.ToString(o.Location)) && slices.Contains(types, string(o.InstanceType)) {
			out = append(out, o)
		}
	}
	return &ec2.DescribeInstanceTypeOfferingsOutput{InstanceTypeOfferings: out}, nil
}

func (f *fakeAWS) DescribeSpotPriceHistory(_ context.Context, in *ec2.DescribeSpotPriceHistoryInput, _ ...func(*ec2.Options)) (*ec2.DescribeSpotPriceHistoryOutput, error) {
	f.record("DescribeSpotPriceHistory")
	var out []ec2types.SpotPrice
	for _, sp := range f.spotPrices {
		if slices.Contains(in.InstanceTypes, sp.InstanceType) {
			out = append(out, sp)
		}
	}
	return &ec2.DescribeSpotPriceHistoryOutput{SpotPriceHistory: out}, nil
}

func (f *fakeAWS) ListPodIdentityAssociations(_ context.Context, in *eks.ListPodIdentityAssociationsInput, _ ...func(*eks.Options)) (*eks.ListPodIdentityAssociationsOutput, error) {
	f.record("ListPodIdentityAssociations")
	var out []ekstypes.PodIdentityAssociationSummary
	for _, a := range f.podIdentities {
		if aws.ToString(a.Namespace) == aws.ToString(in.Namespace) && aws.ToString(a.ServiceAccount) == aws.ToString(in.ServiceAccount) {
			out = append(out, ekstypes.PodIdentityAssociationSummary{
				AssociationId: a.AssociationId, Namespace: a.Namespace, ServiceAccount: a.ServiceAccount,
			})
		}
	}
	return &eks.ListPodIdentityAssociationsOutput{Associations: out}, nil
}

func (f *fakeAWS) CreatePodIdentityAssociation(_ context.Context, in *eks.CreatePodIdentityAssociationInput, _ ...func(*eks.Options)) (*eks.CreatePodIdentityAssociationOutput, error) {
	f.record("CreatePodIdentityAssociation")
	a := ekstypes.PodIdentityAssociation{
		AssociationId: aws.String("association/" + aws.ToString(in.Namespace) + "/" + aws.ToString(in.ServiceAccount)),
		Namespace:     in.Namespace, ServiceAccount: in.ServiceAccount, RoleArn: in.RoleArn,
	}
	f.podIdentities = append(f.podIdentities, a)
	return &eks.CreatePodIdentityAssociationOutput{Association: &a}, nil
}

func (f *fakeAWS) DeletePodIdentityAssociation(_ context.Context, in *eks.DeletePodIdentityAssociationInput, _ ...func(*eks.Options)) (*eks.DeletePodIdentityAssociationOutput, error) {
	f.record("DeletePodIdentityAssociation")
	for i, a := range f.podIdentities {
		if aws.ToString(a.AssociationId) == aws.ToString(in.AssociationId) {
			f.podIdentities = slices.Delete(f.podIdentities, i, i+1)
			return &eks.DeletePodIdentityAssociationOutput{Association: &a}, nil
		}
	}
	return nil, &ekstypes.ResourceNotFoundException{Message: aws.String("association not found")}
}

func (f *fakeAWS) GetRolePolicy(_ context.Context, in *iam.GetRolePolicyInput, _ ...func(*iam.Options)) (*iam.GetRolePolicyOutput, error) {
	f.record("GetRolePolicy")
	doc, ok := f.inlinePolicies[aws.ToString(in.RoleName)][aws.ToString(in.PolicyName)]
	if !ok {
		return nil, &iamtypes.NoSuchEntityException{}
	}
	return &iam.GetRolePolicyOutput{RoleName: in.RoleName, PolicyName: in.PolicyName, PolicyDocument: aws.String(doc)}, nil
}

// PutRolePolicy stores the document URL-encoded, the way IAM returns it.
func (f *fakeAWS) PutRolePolicy(_ context.Context, in *iam.PutRolePolicyInput, _ ...func(*iam.Options)) (*iam.PutRolePolicyOutput, error) {
	f.record("PutRolePolicy")
	role := aws.ToString(in.RoleName)
	if f.inlinePolicies == nil {
		f.inlinePolicies = map[string]map[string]string{}
	}
	if f.inlinePolicies[role] == nil {
		f.inlinePolicies[role] = map[string]string{}
	}
	f.inlinePolicies[role][aws.ToString(in.PolicyName)] = url.QueryEscape(aws.ToString(in.PolicyDocument))
	return &iam.PutRolePolicyOutput{}, nil
}

func (f *fakeAWS) ListRolePolicies(_ context.Context, in *iam.ListRolePoliciesInput, _ ...func(*iam.Options)) (*iam.ListRolePoliciesOutput, error) {
	f.record("ListRolePolicies")
	var names []string
	for name := range f.inlinePolicies[aws.ToString(in.RoleName)] {
		names = append(names, name)
	}
	return &iam.ListRolePoliciesOutput{PolicyNames: names}, nil
}

func (f *fakeAWS) DeleteRolePolicy(_ context.Context, in *iam.DeleteRolePolicyInput, _ ...func(*iam.Options)) (*iam.DeleteRolePolicyOutput, error) {
	f.record("DeleteRolePolicy")
	delete(f.inlinePolicies[aws.ToString(in.RoleName)], aws.ToString(in.PolicyName))
	return &iam.DeleteRolePolicyOutput{}, nil
}
