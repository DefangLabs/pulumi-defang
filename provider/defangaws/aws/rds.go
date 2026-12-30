package aws

import (
	"errors"
	"fmt"
	"math"
	"sort"

	"github.com/DefangLabs/pulumi-defang/provider/common"
	"github.com/DefangLabs/pulumi-defang/provider/compose"
	"github.com/pulumi/pulumi-aws/sdk/v7/go/aws/ec2"
	"github.com/pulumi/pulumi-aws/sdk/v7/go/aws/rds"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
)

var ErrPostgresConfigNil = errors.New("postgres config is nil")

type RDSResult struct {
	Instance *rds.Instance
}

// nodeInfo describes an RDS instance type's resources and cost.
type nodeInfo struct {
	vcpu int
	gib  float64
	cost float64
}

const costEpsilon = 0.001 // bias for old-generation instances (prefer new gen)

// DB instance type catalogs.
// CPU/Memory/Pricing from:
// https://aws.amazon.com/rds/instance-types/
// https://aws.amazon.com/rds/postgresql/pricing/
// https://instances.vantage.sh

// Burstable instances (t4g Graviton, t3 Intel).
var burstableNodeTypes = map[string]nodeInfo{
	"db.t4g.micro":   {vcpu: 2, gib: 1, cost: 0.016},
	"db.t4g.small":   {vcpu: 2, gib: 2, cost: 0.032},
	"db.t4g.medium":  {vcpu: 2, gib: 4, cost: 0.065},
	"db.t4g.large":   {vcpu: 2, gib: 8, cost: 0.129},
	"db.t4g.xlarge":  {vcpu: 4, gib: 16, cost: 0.258},
	"db.t4g.2xlarge": {vcpu: 8, gib: 32, cost: 0.517},

	"db.t3.micro":   {vcpu: 2, gib: 1, cost: 0.018},
	"db.t3.small":   {vcpu: 2, gib: 2, cost: 0.036},
	"db.t3.medium":  {vcpu: 2, gib: 4, cost: 0.072},
	"db.t3.large":   {vcpu: 2, gib: 8, cost: 0.145},
	"db.t3.xlarge":  {vcpu: 4, gib: 16, cost: 0.29},
	"db.t3.2xlarge": {vcpu: 8, gib: 32, cost: 0.579},
}

// General purpose instances (m7g Graviton, m6g Graviton, m6i Intel).
var generalNodeTypes = map[string]nodeInfo{
	"db.m7g.large":    {vcpu: 2, gib: 8, cost: 0.168},
	"db.m7g.xlarge":   {vcpu: 4, gib: 16, cost: 0.337},
	"db.m7g.2xlarge":  {vcpu: 8, gib: 32, cost: 0.674},
	"db.m7g.4xlarge":  {vcpu: 16, gib: 64, cost: 1.348},
	"db.m7g.8xlarge":  {vcpu: 32, gib: 128, cost: 2.696},
	"db.m7g.12xlarge": {vcpu: 48, gib: 192, cost: 4.044},
	"db.m7g.16xlarge": {vcpu: 64, gib: 256, cost: 5.392},

	"db.m6g.large":    {vcpu: 2, gib: 8, cost: 0.159},
	"db.m6g.xlarge":   {vcpu: 4, gib: 16, cost: 0.318},
	"db.m6g.2xlarge":  {vcpu: 8, gib: 32, cost: 0.636},
	"db.m6g.4xlarge":  {vcpu: 16, gib: 64, cost: 1.272},
	"db.m6g.8xlarge":  {vcpu: 32, gib: 128, cost: 2.544},
	"db.m6g.12xlarge": {vcpu: 48, gib: 192, cost: 3.816},
	"db.m6g.16xlarge": {vcpu: 64, gib: 256, cost: 5.088},

	"db.m6i.large":    {vcpu: 2, gib: 8, cost: 0.178},
	"db.m6i.xlarge":   {vcpu: 4, gib: 16, cost: 0.356},
	"db.m6i.2xlarge":  {vcpu: 8, gib: 32, cost: 0.712},
	"db.m6i.4xlarge":  {vcpu: 16, gib: 64, cost: 1.424},
	"db.m6i.8xlarge":  {vcpu: 32, gib: 128, cost: 2.848},
	"db.m6i.12xlarge": {vcpu: 48, gib: 192, cost: 4.272},
	"db.m6i.16xlarge": {vcpu: 64, gib: 256, cost: 5.696},
	"db.m6i.24xlarge": {vcpu: 96, gib: 384, cost: 8.544},
	"db.m6i.32xlarge": {vcpu: 128, gib: 512, cost: 11.392},
}

// Memory-optimized instances (r7g Graviton, r6g Graviton, r6i Intel).
var memoryOptimizedNodeTypes = map[string]nodeInfo{
	"db.r7g.large":    {vcpu: 2, gib: 16, cost: 0.239},
	"db.r7g.xlarge":   {vcpu: 4, gib: 32, cost: 0.478},
	"db.r7g.2xlarge":  {vcpu: 8, gib: 64, cost: 0.956},
	"db.r7g.4xlarge":  {vcpu: 16, gib: 128, cost: 1.913},
	"db.r7g.8xlarge":  {vcpu: 32, gib: 256, cost: 3.825},
	"db.r7g.12xlarge": {vcpu: 48, gib: 384, cost: 5.738},
	"db.r7g.16xlarge": {vcpu: 64, gib: 512, cost: 7.65},

	"db.r6g.large":    {vcpu: 2, gib: 16, cost: 0.225},
	"db.r6g.xlarge":   {vcpu: 4, gib: 32, cost: 0.45},
	"db.r6g.2xlarge":  {vcpu: 8, gib: 64, cost: 0.899},
	"db.r6g.4xlarge":  {vcpu: 16, gib: 128, cost: 1.798},
	"db.r6g.8xlarge":  {vcpu: 32, gib: 256, cost: 3.597},
	"db.r6g.12xlarge": {vcpu: 48, gib: 384, cost: 5.395},
	"db.r6g.16xlarge": {vcpu: 64, gib: 512, cost: 7.194},

	"db.r6i.large":    {vcpu: 2, gib: 16, cost: 0.25},
	"db.r6i.xlarge":   {vcpu: 4, gib: 32, cost: 0.5},
	"db.r6i.2xlarge":  {vcpu: 8, gib: 64, cost: 1},
	"db.r6i.4xlarge":  {vcpu: 16, gib: 128, cost: 2},
	"db.r6i.8xlarge":  {vcpu: 32, gib: 256, cost: 4},
	"db.r6i.12xlarge": {vcpu: 48, gib: 384, cost: 6},
	"db.r6i.16xlarge": {vcpu: 64, gib: 512, cost: 8},
	"db.r6i.24xlarge": {vcpu: 96, gib: 768, cost: 12},
	"db.r6i.32xlarge": {vcpu: 128, gib: 1024, cost: 16},
}

// nodeTypeCatalogs maps recipe rds-node-type values to their catalog search order.
var nodeTypeCatalogs = map[string][]map[string]nodeInfo{
	"burstable":        {burstableNodeTypes, generalNodeTypes, memoryOptimizedNodeTypes},
	"general":          {generalNodeTypes, memoryOptimizedNodeTypes},
	"memory-optimized": {memoryOptimizedNodeTypes},
}

// rdsInstanceClass returns the cheapest RDS instance class that meets CPU/memory requirements.
// nodeType controls which tiers to consider: "burstable", "general", or "memory-optimized".
func rdsInstanceClass(minCPUs float64, minMemoryMiB int, nodeType string) string {
	minGiB := float64(minMemoryMiB) / 1024

	catalogs, ok := nodeTypeCatalogs[nodeType]
	if !ok {
		catalogs = nodeTypeCatalogs["burstable"]
	}

	for _, catalog := range catalogs {
		if name := cheapestMatch(catalog, minCPUs, minGiB); name != "" {
			return name
		}
	}

	// Fallback: cheapest burstable
	return "db.t4g.micro"
}

// cheapestMatch finds the cheapest instance in catalog with at least minCPUs vCPUs and minGiB memory.
func cheapestMatch(catalog map[string]nodeInfo, minCPUs float64, minGiB float64) string {
	type entry struct {
		name string
		cost float64
	}
	var matches []entry
	minVcpu := int(math.Ceil(minCPUs))
	for name, info := range catalog {
		if info.vcpu >= minVcpu && info.gib >= minGiB {
			matches = append(matches, entry{name, info.cost})
		}
	}
	if len(matches) == 0 {
		return ""
	}
	sort.Slice(matches, func(i, j int) bool {
		return matches[i].cost < matches[j].cost
	})
	return matches[0].name
}

const defaultPostgresPort int32 = 5432

// CreateRDS creates a managed RDS Postgres instance for a service.
//
//nolint:funlen
func CreateRDS(
	ctx *pulumi.Context,
	configProvider compose.ConfigProvider,
	serviceName string,
	svc compose.ServiceConfig,
	vpcID pulumi.StringInput,
	privateSubnetIDs pulumi.StringArrayInput,
	privateSgID pulumi.StringPtrInput,
	alarmTopicArn pulumi.StringInput,
	deps []pulumi.Resource,
	opt pulumi.ResourceOrInvokeOption,
) (*RDSResult, error) {
	pg := svc.ResolvePostgres(ctx, configProvider, opt)
	if pg == nil {
		return nil, ErrPostgresConfigNil
	}

	port := defaultPostgresPort
	if len(svc.Ports) > 0 && svc.Ports[0].Target > 0 {
		port = svc.Ports[0].Target
	}

	tags := pulumi.StringMap{
		"defang:service": pulumi.String(serviceName),
	}

	// Create DB subnet group. AWS rejects uppercase in the name, so use a
	// lowercased Pulumi resource name — autoname will then produce a valid
	// "<safe>-<hex>" value. Rely on Pulumi's autoname for uniqueness across stacks.
	var subnetGroupName pulumi.StringPtrOutput
	if privateSubnetIDs != nil {
		subnetGroup, err := rds.NewSubnetGroup(ctx, serviceName, &rds.SubnetGroupArgs{
			Description: pulumi.String(common.DefangComment),
			SubnetIds:   privateSubnetIDs,
			Tags:        tags,
			// The legacy CD named this one after the bare service, with no stack
			// prefix (postgres.ts: new aws.rds.SubnetGroup(service_name)).
		}, pulumi.Composite(opt, legacyAlias(serviceName)))
		if err != nil {
			return nil, fmt.Errorf("creating DB subnet group: %w", err)
		}
		subnetGroupName = subnetGroup.Name.ToStringPtrOutput()
	}

	// The service SG is only referenced when supplied; standalone Construct
	// callers (e.g. unit tests) may omit it.
	var ingressSGs pulumi.StringArray
	if privateSgID != nil {
		ingressSGs = pulumi.StringArray{privateSgID.ToStringPtrOutput().Elem()}
	}
	rdsSG, err := ec2.NewSecurityGroup(ctx, serviceName, &ec2.SecurityGroupArgs{
		VpcId:       vpcID.ToStringOutput(),
		Description: pulumi.String("RDS security group for " + serviceName),
		Ingress: ec2.SecurityGroupIngressArray{
			&ec2.SecurityGroupIngressArgs{
				Description:    pulumi.String("Allow incoming Postgres traffic"),
				Protocol:       pulumi.String("tcp"),
				FromPort:       pulumi.Int(port),
				ToPort:         pulumi.Int(port),
				SecurityGroups: ingressSGs,
			},
		},
		Egress: ec2.SecurityGroupEgressArray{
			&ec2.SecurityGroupEgressArgs{
				Protocol:   pulumi.String("-1"),
				FromPort:   pulumi.Int(0),
				ToPort:     pulumi.Int(0),
				CidrBlocks: pulumi.StringArray{pulumi.String("0.0.0.0/0")},
			},
		},
		Tags: tags,
	}, pulumi.Composite(opt,
		pulumi.Timeouts(&pulumi.CustomTimeouts{Delete: "2m"}),
		// createSecurityGroup() registered every SG under stack(name).
		legacyAlias(legacyStackName(ctx, serviceName)),
	))
	if err != nil {
		return nil, fmt.Errorf("creating RDS security group: %w", err)
	}

	instanceClass := rdsInstanceClass(svc.GetCPUs(), svc.GetMemoryMiB(), RDSNodeType.Get(ctx))

	// Final snapshot: create one when deletion protection is on (production)
	deletionProtection := DeletionProtection.Get(ctx)
	skipFinalSnapshot := !deletionProtection
	var finalSnapshotIdentifier pulumi.StringPtrInput
	if !skipFinalSnapshot {
		finalSnapshotIdentifier = pulumi.String(fmt.Sprintf("%s-%s-%s-final", ctx.Project(), ctx.Stack(), serviceName))
	}

	backupRetentionDays := BackupRetentionDays.Get(ctx)

	rdsArgs := &rds.InstanceArgs{
		AllocatedStorage:         pulumi.Int(20),
		MaxAllocatedStorage:      pulumi.Int(500),
		Engine:                   pulumi.String("postgres"),
		EngineVersion:            pg.Version,
		InstanceClass:            pulumi.String(instanceClass),
		DbName:                   pg.DBName,
		Username:                 pg.Username,
		Password:                 pg.Password,
		AllowMajorVersionUpgrade: pulumi.Bool(pg.AllowDowntime),
		ApplyImmediately:         pulumi.Bool(pg.AllowDowntime),
		DbSubnetGroupName:        subnetGroupName,
		VpcSecurityGroupIds:      pulumi.StringArray{rdsSG.ID()},
		SkipFinalSnapshot:        pulumi.Bool(skipFinalSnapshot),
		FinalSnapshotIdentifier:  finalSnapshotIdentifier,
		PubliclyAccessible:       pulumi.Bool(false),
		DeletionProtection:       pulumi.Bool(deletionProtection),
		StorageEncrypted:         pulumi.Bool(true),
		AutoMinorVersionUpgrade:  pulumi.Bool(true),
		BackupRetentionPeriod:    pulumi.Int(backupRetentionDays),
		Tags:                     tags,
	}
	if backupRetentionDays > 0 {
		rdsArgs.BackupWindow = pulumi.String(BackupWindow.Get(ctx))
	}
	if pg.FromSnapshot != "" {
		rdsArgs.SnapshotIdentifier = pulumi.String(pg.FromSnapshot)
	}

	// IgnoreChanges on storageEncrypted: pre-existing instances created when the
	// (now-removed) `storage-encrypted` recipe defaulted to false would otherwise
	// force-replace on next up. RDS can't toggle encryption in-place, so we
	// preserve the existing instance and leave migration to the operator.
	rdsOpts := []pulumi.ResourceOption{opt, pulumi.IgnoreChanges([]string{"storageEncrypted"}),
		legacyAlias(legacyRdsInstanceName(ctx, serviceName))}
	// Leave backup and deletion-protection settings alone when the recipe has no opinion on them.
	rdsOpts = append(rdsOpts, common.IgnoreUnlessSet(ctx,
		[]string{"backupRetentionPeriod", "backupWindow"}, BackupRetentionDays, BackupWindow)...)
	rdsOpts = append(rdsOpts, common.IgnoreUnlessSet(ctx,
		[]string{"deletionProtection"}, DeletionProtection)...)
	if len(deps) > 0 {
		rdsOpts = append(rdsOpts, pulumi.DependsOn(deps))
	}
	instance, err := rds.NewInstance(ctx, serviceName, rdsArgs, rdsOpts...)
	if err != nil {
		return nil, fmt.Errorf("creating RDS instance: %w", err)
	}

	// Free-storage threshold sits below the 10%-free trigger of RDS storage
	// autoscaling, so it only fires when autoscaling can't keep up or the
	// maxAllocatedStorage cap is reached.
	err = createDBAlarms(ctx, serviceName, "AWS/RDS",
		pulumi.StringMap{"DBInstanceIdentifier": instance.Identifier}, tags, alarmTopicArn, []dbAlarm{
			{
				suffix:             "cpu-usage",
				metricName:         "CPUUtilization",
				comparisonOperator: "GreaterThanThreshold",
				threshold:          80,
				statistic:          "Maximum",
				description:        "RDS CPU usage has exceeded 80%",
			},
			{
				suffix:             "free-storage",
				metricName:         "FreeStorageSpace",
				comparisonOperator: "LessThanThreshold",
				threshold:          1 << 30, // 1 GiB
				statistic:          "Minimum",
				description:        "RDS free storage space is below 1 GiB",
			},
		}, opt)
	if err != nil {
		return nil, err
	}

	result := &RDSResult{
		Instance: instance,
	}

	return result, nil
}
