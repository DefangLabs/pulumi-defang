package aws

import (
	"errors"
	"fmt"
	"strings"

	"github.com/DefangLabs/pulumi-defang/provider/common"
	"github.com/DefangLabs/pulumi-defang/provider/compose"
	"github.com/blang/semver"
	"github.com/pulumi/pulumi-aws/sdk/v7/go/aws/ec2"
	awselasticache "github.com/pulumi/pulumi-aws/sdk/v7/go/aws/elasticache"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
)

var ErrRedisConfigNil = errors.New("redis config is nil")

const (
	engineRedis  = "redis"
	engineValkey = "valkey"
)

// detectRedisEngine returns the engine (redis vs valkey) and version derived
// from the service's image name; defaults to "redis" with no version when the
// image is unset or a dynamic Output.
func detectRedisEngine(svc compose.ServiceConfig) (string, string) {
	engine := engineRedis
	var engineVersion string
	if img := svc.StaticImage(); img != nil {
		if strings.Contains(strings.ToLower(*img), engineValkey) {
			engine = engineValkey
		}
		if tag := compose.ParseImageTag(*img); tag != "" {
			engineVersion = tag
		}
	}
	return engine, engineVersion
}

type ElasticacheResult struct {
	Address pulumi.StringOutput // primary or configuration endpoint address
	// ClusterID is the ElastiCache replication group ID or the MemoryDB
	// cluster name, for downstream consumers such as CloudWatch alarms.
	ClusterID pulumi.StringOutput
}

// ElastiCache node type catalogs.
// CPU/Memory/Pricing from:
// https://aws.amazon.com/elasticache/pricing/
// https://instances.vantage.sh/?filter=cache

// Burstable cache instances (t4g Graviton, t3 Intel).
var cacheBurstableNodeTypes = map[string]nodeInfo{
	"cache.t4g.micro":  {vcpu: 2, gib: 0.5, cost: 0.016},
	"cache.t4g.small":  {vcpu: 2, gib: 1.37, cost: 0.032},
	"cache.t4g.medium": {vcpu: 2, gib: 3.09, cost: 0.065},

	"cache.t3.micro":  {vcpu: 2, gib: 0.5, cost: 0.017},
	"cache.t3.small":  {vcpu: 2, gib: 1.37, cost: 0.034},
	"cache.t3.medium": {vcpu: 2, gib: 3.09, cost: 0.068},
}

// General-purpose small cache instances (m7g.large, m6g.large, m5.large, m4.large).
var cacheGeneralSmallNodeTypes = map[string]nodeInfo{
	"cache.m7g.large": {vcpu: 2, gib: 6.38, cost: 0.158},
	"cache.m6g.large": {vcpu: 2, gib: 6.38, cost: 0.149},
	"cache.m5.large":  {vcpu: 2, gib: 6.38, cost: 0.156},
	"cache.m4.large":  {vcpu: 2, gib: 6.42, cost: 0.156 + costEpsilon},
}

// General-purpose cache instances (m7g, m6g, m5, m4 Graviton/Intel).
var cacheGeneralNodeTypes = map[string]nodeInfo{
	// includes small
	"cache.m7g.large":    {vcpu: 2, gib: 6.38, cost: 0.158},
	"cache.m7g.xlarge":   {vcpu: 4, gib: 12.93, cost: 0.315},
	"cache.m7g.2xlarge":  {vcpu: 8, gib: 26.04, cost: 0.629},
	"cache.m7g.4xlarge":  {vcpu: 16, gib: 52.26, cost: 1.257},
	"cache.m7g.8xlarge":  {vcpu: 32, gib: 103.68, cost: 2.514},
	"cache.m7g.12xlarge": {vcpu: 48, gib: 157.12, cost: 3.77},
	"cache.m7g.16xlarge": {vcpu: 64, gib: 209.55, cost: 5.028},

	"cache.m6g.large":    {vcpu: 2, gib: 6.38, cost: 0.149},
	"cache.m6g.xlarge":   {vcpu: 4, gib: 12.93, cost: 0.297},
	"cache.m6g.2xlarge":  {vcpu: 8, gib: 26.04, cost: 0.593},
	"cache.m6g.4xlarge":  {vcpu: 16, gib: 52.26, cost: 1.186},
	"cache.m6g.8xlarge":  {vcpu: 32, gib: 103.68, cost: 2.372},
	"cache.m6g.12xlarge": {vcpu: 48, gib: 157.12, cost: 3.557},
	"cache.m6g.16xlarge": {vcpu: 64, gib: 209.55, cost: 4.743},

	"cache.m5.large":    {vcpu: 2, gib: 6.38, cost: 0.156},
	"cache.m5.xlarge":   {vcpu: 4, gib: 12.93, cost: 0.311},
	"cache.m5.2xlarge":  {vcpu: 8, gib: 26.04, cost: 0.623},
	"cache.m5.4xlarge":  {vcpu: 16, gib: 52.26, cost: 1.245},
	"cache.m5.12xlarge": {vcpu: 48, gib: 157.12, cost: 3.744},
	"cache.m5.24xlarge": {vcpu: 96, gib: 314.32, cost: 7.488},

	"cache.m4.large":    {vcpu: 2, gib: 6.42, cost: 0.156 + costEpsilon},
	"cache.m4.xlarge":   {vcpu: 4, gib: 14.28, cost: 0.311 + costEpsilon},
	"cache.m4.2xlarge":  {vcpu: 8, gib: 29.7, cost: 0.623 + costEpsilon},
	"cache.m4.4xlarge":  {vcpu: 16, gib: 60.78, cost: 1.245 + costEpsilon},
	"cache.m4.10xlarge": {vcpu: 40, gib: 154.64, cost: 3.112 + costEpsilon},
}

// Memory-optimized cache instances (r7g, r6g, r5, r4).
var cacheMemoryOptimizedNodeTypes = map[string]nodeInfo{
	"cache.r7g.large":    {vcpu: 2, gib: 13.07, cost: 0.219},
	"cache.r7g.xlarge":   {vcpu: 4, gib: 26.32, cost: 0.437},
	"cache.r7g.2xlarge":  {vcpu: 8, gib: 52.82, cost: 0.873},
	"cache.r7g.4xlarge":  {vcpu: 16, gib: 105.81, cost: 1.745},
	"cache.r7g.8xlarge":  {vcpu: 32, gib: 209.55, cost: 3.491},
	"cache.r7g.12xlarge": {vcpu: 48, gib: 317.77, cost: 5.235},
	"cache.r7g.16xlarge": {vcpu: 64, gib: 419.09, cost: 6.981},

	"cache.r6g.large":    {vcpu: 2, gib: 13.07, cost: 0.206},
	"cache.r6g.xlarge":   {vcpu: 4, gib: 26.32, cost: 0.411},
	"cache.r6g.2xlarge":  {vcpu: 8, gib: 52.82, cost: 0.821},
	"cache.r6g.4xlarge":  {vcpu: 16, gib: 105.81, cost: 1.642},
	"cache.r6g.8xlarge":  {vcpu: 32, gib: 209.55, cost: 3.284},
	"cache.r6g.12xlarge": {vcpu: 48, gib: 317.77, cost: 4.925},
	"cache.r6g.16xlarge": {vcpu: 64, gib: 419.09, cost: 6.567},

	"cache.r5.large":    {vcpu: 2, gib: 13.07, cost: 0.216},
	"cache.r5.xlarge":   {vcpu: 4, gib: 26.32, cost: 0.431},
	"cache.r5.2xlarge":  {vcpu: 8, gib: 52.82, cost: 0.862},
	"cache.r5.4xlarge":  {vcpu: 16, gib: 105.81, cost: 1.724},
	"cache.r5.12xlarge": {vcpu: 48, gib: 317.77, cost: 5.184},
	"cache.r5.24xlarge": {vcpu: 96, gib: 635.61, cost: 10.368},

	"cache.r4.large":    {vcpu: 2, gib: 12.3, cost: 0.228},
	"cache.r4.xlarge":   {vcpu: 4, gib: 25.05, cost: 0.455},
	"cache.r4.2xlarge":  {vcpu: 8, gib: 50.47, cost: 0.91},
	"cache.r4.4xlarge":  {vcpu: 16, gib: 101.38, cost: 1.82},
	"cache.r4.8xlarge":  {vcpu: 32, gib: 203.26, cost: 3.64},
	"cache.r4.16xlarge": {vcpu: 64, gib: 407, cost: 7.28},
}

// Memory-optimized cache instances with data tiering (r6gd).
var cacheMemoryOptimizedDataTieringNodeTypes = map[string]nodeInfo{
	"cache.r6gd.xlarge":   {vcpu: 4, gib: 99.33, cost: 0.781},
	"cache.r6gd.2xlarge":  {vcpu: 8, gib: 199.07, cost: 1.56},
	"cache.r6gd.4xlarge":  {vcpu: 16, gib: 398.14, cost: 3.12},
	"cache.r6gd.8xlarge":  {vcpu: 32, gib: 796.28, cost: 6.24},
	"cache.r6gd.12xlarge": {vcpu: 48, gib: 1194.42, cost: 9.358},
	"cache.r6gd.16xlarge": {vcpu: 64, gib: 1592.56, cost: 12.477},
}

// Network-optimized cache instances (c7gn).
var cacheNetworkOptimizedNodeTypes = map[string]nodeInfo{
	"cache.c7gn.large":    {vcpu: 2, gib: 3.09, cost: 0.255},
	"cache.c7gn.xlarge":   {vcpu: 4, gib: 6.38, cost: 0.509},
	"cache.c7gn.2xlarge":  {vcpu: 8, gib: 12.94, cost: 1.018},
	"cache.c7gn.4xlarge":  {vcpu: 16, gib: 26.05, cost: 2.037},
	"cache.c7gn.8xlarge":  {vcpu: 32, gib: 52.26, cost: 4.073},
	"cache.c7gn.12xlarge": {vcpu: 48, gib: 78.56, cost: 6.11},
	"cache.c7gn.16xlarge": {vcpu: 64, gib: 105.81, cost: 8.147},
}

// cacheNodeTypeCatalogs maps recipe node-type values to their catalog search order.
var cacheNodeTypeCatalogs = map[string][]map[string]nodeInfo{
	"burstable":                          {cacheBurstableNodeTypes, cacheGeneralNodeTypes, cacheMemoryOptimizedNodeTypes},
	"general":                            {cacheGeneralNodeTypes, cacheMemoryOptimizedNodeTypes},
	"general-small":                      {cacheGeneralSmallNodeTypes},
	"memory-optimized":                   {cacheMemoryOptimizedNodeTypes},
	"memory-optimized-with-data-tiering": {cacheMemoryOptimizedDataTieringNodeTypes},
	"network-optimized":                  {cacheNetworkOptimizedNodeTypes},
}

// cacheNodeType returns the cheapest ElastiCache node type meeting CPU/memory requirements.
// nodeType controls which tiers to consider: "burstable", "general", or "memory-optimized".
func cacheNodeType(minCPUs float64, minMemoryMiB int, nodeType string) string {
	minGiB := float64(minMemoryMiB) / 1024

	catalogs, ok := cacheNodeTypeCatalogs[nodeType]
	if !ok {
		catalogs = cacheNodeTypeCatalogs["burstable"]
	}

	for _, catalog := range catalogs {
		if name := cheapestMatch(catalog, minCPUs, minGiB); name != "" {
			return name
		}
	}

	// Fallback: cheapest burstable
	return "cache.t4g.micro"
}

// transitEncryptionSupported returns true for valkey or redis >= 7.0.5.
// "Transit encryption mode is not supported for engine version 6.2.6.
// Please use engine version 7.0.5 or higher."
func transitEncryptionSupported(engine, engineVersion string) bool {
	if engine == engineValkey {
		return true
	}
	if engineVersion == "" {
		return false
	}
	v, err := semver.ParseTolerant(engineVersion)
	if err != nil {
		return false
	}
	min705, _ := semver.ParseTolerant("7.0.5")
	return v.GTE(min705)
}

// CreateElasticache creates a managed ElastiCache Redis/Valkey replication group for a service.
//
//nolint:funlen
func CreateElasticache(
	ctx *pulumi.Context,
	serviceName string,
	svc compose.ServiceConfig,
	vpcID pulumi.StringInput,
	privateSubnetIDs pulumi.StringArrayInput,
	privateSgID pulumi.StringPtrInput,
	alarmTopicArn pulumi.StringInput,
	deps []pulumi.Resource,
	opts ...pulumi.ResourceOption,
) (*ElasticacheResult, error) {
	if svc.Redis == nil {
		return nil, ErrRedisConfigNil
	}

	engine, engineVersion := detectRedisEngine(svc)

	allowDowntime := false
	if svc.Redis.AllowDowntime != nil {
		allowDowntime = *svc.Redis.AllowDowntime
	}

	// Redis port: use first declared port or default 6379.
	port := 6379
	if len(svc.Ports) > 0 {
		port = int(svc.Ports[0].Target)
	}

	tags := pulumi.StringMap{
		"defang:service": pulumi.String(serviceName),
	}

	// Create ElastiCache subnet group (always private). AWS rejects uppercase in
	// the name; pass a lowercased Pulumi resource name so autoname produces a
	// valid "<safe>-<hex>" value.
	var subnetGroupName pulumi.StringPtrOutput
	if privateSubnetIDs != nil {
		subnetGroup, err := awselasticache.NewSubnetGroup(ctx, serviceName, &awselasticache.SubnetGroupArgs{
			Description: pulumi.String(common.DefangComment),
			SubnetIds:   privateSubnetIDs,
			Tags:        tags,
			// stack(service_name) in the legacy CD (redis.ts).
		}, common.MergeOptions(opts,
			append(svc.AliasOptions(compose.AliasSubnetGroup),
				legacyAlias(legacyStackName(ctx, serviceName)))...)...)
		if err != nil {
			return nil, fmt.Errorf("creating ElastiCache subnet group: %w", err)
		}
		subnetGroupName = subnetGroup.Name.ToStringPtrOutput()
	}

	// The service SG is only referenced when supplied; standalone Construct
	// callers (e.g. unit tests) may omit it.
	var ingressSGs pulumi.StringArray
	if privateSgID != nil {
		ingressSGs = pulumi.StringArray{privateSgID.ToStringPtrOutput().Elem()}
	}
	cacheSG, err := ec2.NewSecurityGroup(ctx, serviceName, &ec2.SecurityGroupArgs{
		VpcId:       vpcID.ToStringOutput(),
		Description: pulumi.String("ElastiCache security group for " + serviceName),
		Ingress: ec2.SecurityGroupIngressArray{
			&ec2.SecurityGroupIngressArgs{
				Description:    pulumi.String("Allow incoming Redis traffic"),
				Protocol:       pulumi.String("tcp"),
				FromPort:       pulumi.Int(port),
				ToPort:         pulumi.Int(port),
				SecurityGroups: ingressSGs,
			},
		},
		Egress: ec2.SecurityGroupEgressArray{
			&ec2.SecurityGroupEgressArgs{
				Description: pulumi.String("Allow all outbound traffic"),
				Protocol:    pulumi.String("-1"),
				FromPort:    pulumi.Int(0),
				ToPort:      pulumi.Int(0),
				CidrBlocks:  pulumi.StringArray{pulumi.String("0.0.0.0/0")},
			},
		},
		Tags: tags,
	}, common.MergeOptions(common.MergeOptions(opts, svc.AliasOptions(compose.AliasSecurityGroup)...),
		pulumi.Timeouts(&pulumi.CustomTimeouts{Delete: "2m"}),
		// createSecurityGroup() registered every SG under stack(name).
		legacyAlias(legacyStackName(ctx, serviceName)),
	)...)
	if err != nil {
		return nil, fmt.Errorf("creating ElastiCache security group: %w", err)
	}

	nodeType := cacheNodeType(svc.GetCPUs(), svc.GetMemoryMiB(), RDSNodeType.Get(ctx))
	replicas := svc.GetReplicas()
	transitEncryption := transitEncryptionSupported(engine, engineVersion)
	deletionProtection := DeletionProtection.Get(ctx)

	// Final snapshot: create one when deletion protection is on (production)
	var finalSnapshotIdentifier pulumi.StringPtrInput
	if deletionProtection {
		finalSnapshotIdentifier = pulumi.String(fmt.Sprintf("%s-%s-%s-final", ctx.Project(), ctx.Stack(), serviceName))
	}

	rgArgs := &awselasticache.ReplicationGroupArgs{
		ApplyImmediately:         pulumi.Bool(allowDowntime),
		AtRestEncryptionEnabled:  pulumi.Bool(true),
		AutomaticFailoverEnabled: pulumi.Bool(replicas > 1),
		AutoMinorVersionUpgrade:  pulumi.Bool(true),
		Description:              pulumi.String(common.DefangComment),
		Engine:                   pulumi.String(engine),
		FinalSnapshotIdentifier:  finalSnapshotIdentifier,
		MultiAzEnabled:           pulumi.Bool(replicas > 1),
		NodeType:                 pulumi.String(nodeType),
		NumCacheClusters:         pulumi.Int(replicas),
		Port:                     pulumi.Int(port),
		SecurityGroupIds:         pulumi.StringArray{cacheSG.ID()},
		SubnetGroupName:          subnetGroupName,
		Tags:                     tags,
		TransitEncryptionEnabled: pulumi.Bool(transitEncryption),
	}
	if engineVersion != "" {
		rgArgs.EngineVersion = pulumi.String(engineVersion)
	}
	if replicas > 1 && deletionProtection {
		rgArgs.ClusterMode = pulumi.String("compatible")
	}
	if transitEncryption {
		rgArgs.TransitEncryptionMode = pulumi.String("preferred")
	}
	if svc.Redis.FromSnapshot != nil && *svc.Redis.FromSnapshot != "" {
		rgArgs.SnapshotName = pulumi.String(*svc.Redis.FromSnapshot)
	}
	backupRetentionDays := BackupRetentionDays.Get(ctx)
	if backupRetentionDays > 0 {
		rgArgs.SnapshotRetentionLimit = pulumi.Int(backupRetentionDays)
		rgArgs.SnapshotWindow = pulumi.String("09:30-10:30")
	}

	clusterOpts := common.MergeOptions(opts,
		// The legacy CD named the replication group after the bare service.
		append(svc.AliasOptions(compose.AliasCluster), legacyAlias(serviceName))...)
	clusterOpts = append(clusterOpts, pulumi.IgnoreChanges([]string{
		"atRestEncryptionEnabled",
		"authToken", // TODO: allow user to set authToken via config
		"authTokenUpdateStrategy",
		"clusterMode",
		"finalSnapshotIdentifier",
		"maintenanceWindow",
		"snapshotWindow",
		"transitEncryptionMode",
	}))
	// Leave snapshots alone when the recipe has no opinion on backups.
	clusterOpts = append(clusterOpts, common.IgnoreUnlessSet(ctx,
		[]string{"snapshotRetentionLimit"}, BackupRetentionDays)...)
	if len(deps) > 0 {
		clusterOpts = append(clusterOpts, pulumi.DependsOn(deps))
	}
	rg, err := awselasticache.NewReplicationGroup(ctx, serviceName, rgArgs, clusterOpts...)
	if err != nil {
		return nil, fmt.Errorf("creating ElastiCache replication group: %w", err)
	}

	// ElastiCache metrics are per member cache cluster, not per replication
	// group. MemberClusters carries the actual member IDs — their naming
	// differs between cluster-mode-disabled ("<rg-id>-00N") and "compatible"
	// groups, so don't reconstruct them. EngineCPUUtilization tracks the
	// (single) Redis thread, which saturates well before host CPUUtilization
	// on multi-vCPU nodes.
	for i := range replicas {
		err = createDBAlarms(ctx, fmt.Sprintf("%s-%03d", serviceName, i+1), "AWS/ElastiCache",
			pulumi.StringMap{"CacheClusterId": rg.MemberClusters.Index(pulumi.Int(i))}, tags, alarmTopicArn, []dbAlarm{
				{
					suffix:             "memory-usage",
					metricName:         "DatabaseMemoryUsagePercentage",
					comparisonOperator: "GreaterThanThreshold",
					threshold:          80,
					statistic:          "Maximum",
					description:        "ElastiCache memory usage has exceeded 80%",
				},
				{
					suffix:             "cpu-usage",
					metricName:         "EngineCPUUtilization",
					comparisonOperator: "GreaterThanThreshold",
					threshold:          80,
					statistic:          "Maximum",
					description:        "ElastiCache engine CPU usage has exceeded 80%",
				},
			}, opts...)
		if err != nil {
			return nil, err
		}
	}

	// Use configuration endpoint (cluster mode enabled) if available, else primary endpoint.
	address := pulumi.All(rg.ConfigurationEndpointAddress, rg.PrimaryEndpointAddress).
		ApplyT(
			func(endpoints []any) string {
				cfg := endpoints[0].(string)
				primary := endpoints[1].(string)
				if cfg != "" {
					return cfg
				}
				return primary
			}).(pulumi.StringOutput)

	return &ElasticacheResult{Address: address, ClusterID: rg.ReplicationGroupId}, nil
}
