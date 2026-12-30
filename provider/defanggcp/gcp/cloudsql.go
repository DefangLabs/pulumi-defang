package gcp

import (
	"errors"
	"fmt"

	"github.com/DefangLabs/pulumi-defang/provider/common"
	"github.com/DefangLabs/pulumi-defang/provider/compose"
	"github.com/pulumi/pulumi-gcp/sdk/v9/go/gcp/sql"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
)

var ErrPostgresConfigNil = errors.New("postgres config is nil")

type CloudSQLResult struct {
	Instance *sql.DatabaseInstance
}

// gcpPostgresVersion maps a major version number to the GCP database version string.
// https://cloud.google.com/sql/docs/postgres/db-versions
func gcpPostgresVersion(version int) string {
	switch version {
	case 9:
		return "POSTGRES_9_6" // 9.6 was the only 9.x Cloud SQL offered
	case 10:
		return "POSTGRES_10"
	case 11:
		return "POSTGRES_11"
	case 12:
		return "POSTGRES_12"
	case 13:
		return "POSTGRES_13"
	case 14:
		return "POSTGRES_14"
	case 15:
		return "POSTGRES_15"
	case 16:
		return "POSTGRES_16"
	case 17:
		return "POSTGRES_17"
	default:
		return "POSTGRES_17"
	}
}

// cloudSQLTier maps CPU/memory to a Cloud SQL tier.
func cloudSQLTier(cpus float64, memMiB int) string {
	if cpus <= 1 && memMiB <= 600 {
		return "db-f1-micro"
	}
	if cpus <= 1 && memMiB <= 1700 {
		return "db-g1-small"
	}

	// Custom tier
	cpu := int(cpus)
	switch {
	case cpu <= 1:
		cpu = 1
	case cpu > 96:
		cpu = 96
	default:
		cpu = (cpu + 1) / 2 * 2 // Even numbers only above 1
	}

	mem := memMiB
	switch {
	case mem < 3840:
		mem = 3840
	case mem > 98304:
		mem = 98304
	default:
		mem = (mem + 255) / 256 * 256 // Round up to nearest 256 MiB
	}

	return fmt.Sprintf("db-custom-%d-%d", cpu, mem)
}

// sqlBackupConfig returns the backup configuration the recipe asks for. A retention of 0 means
// backups are explicitly off. nil means the recipe has no opinion (see sqlProtectionOpts).
func sqlBackupConfig(ctx *pulumi.Context) *sql.DatabaseInstanceSettingsBackupConfigurationArgs {
	if !BackupRetentionDays.IsSet(ctx) {
		return nil
	}
	days := BackupRetentionDays.Get(ctx)
	if days == 0 {
		return &sql.DatabaseInstanceSettingsBackupConfigurationArgs{Enabled: pulumi.Bool(false)}
	}
	return &sql.DatabaseInstanceSettingsBackupConfigurationArgs{
		Enabled:                    pulumi.Bool(true),
		PointInTimeRecoveryEnabled: pulumi.Bool(PointInTimeRecovery.Get(ctx)),
		BackupRetentionSettings: &sql.DatabaseInstanceSettingsBackupConfigurationBackupRetentionSettingsArgs{
			RetainedBackups: pulumi.Int(days),
		},
		StartTime:                   pulumi.String("04:00"),
		TransactionLogRetentionDays: pulumi.Int(7),
	}
}

// applySQLProtection enforces the recipe's deletion-protection opinion on the instance: the
// API-level protection, keeping backups after deletion, and a final backup. Nothing is set when
// the recipe has no opinion (see sqlProtectionOpts).
func applySQLProtection(ctx *pulumi.Context, settings *sql.DatabaseInstanceSettingsArgs) {
	if !DeletionProtection.IsSet(ctx) {
		return
	}
	on := DeletionProtection.Get(ctx)
	settings.DeletionProtectionEnabled = pulumi.Bool(on)
	settings.RetainBackupsOnDelete = pulumi.Bool(on)
	settings.FinalBackupConfig = &sql.DatabaseInstanceSettingsFinalBackupConfigArgs{
		Enabled:       pulumi.Bool(on),
		RetentionDays: pulumi.Int(30),
	}
}

// sqlProtectionOpts leaves settings alone that the recipe has no opinion on, so that ones a user
// enabled by hand in the Cloud SQL console are not switched off by the next update, which PUTs the
// saved values back (defang-global#271). Settings the recipe does have an opinion on are enforced.
func sqlProtectionOpts(ctx *pulumi.Context) []pulumi.ResourceOption {
	opts := common.IgnoreUnlessSet(ctx, []string{"settings.backupConfiguration"}, BackupRetentionDays)
	opts = append(opts, common.IgnoreUnlessSet(ctx,
		[]string{"settings.backupConfiguration.pointInTimeRecoveryEnabled"}, PointInTimeRecovery)...)
	return append(opts, common.IgnoreUnlessSet(ctx, []string{
		"settings.retainBackupsOnDelete",
		"settings.deletionProtectionEnabled",
		"settings.finalBackupConfig",
	}, DeletionProtection)...)
}

// sqlSettings builds the instance settings, enforcing the recipe's backup and protection opinions.
func sqlSettings(
	ctx *pulumi.Context,
	svc compose.ServiceConfig,
	infra *SharedInfra,
	tier string,
	backupConf *sql.DatabaseInstanceSettingsBackupConfigurationArgs,
) *sql.DatabaseInstanceSettingsArgs {
	_, onlyPrivateIP := svc.Networks["private"]
	var privateNetwork pulumi.StringPtrInput
	if infra != nil && infra.ServiceConnection != nil {
		privateNetwork = infra.VpcId.ApplyT(func(v string) *string { return &v }).(pulumi.StringPtrOutput)
	}
	settings := &sql.DatabaseInstanceSettingsArgs{
		Tier:                pulumi.String(tier),
		Edition:             pulumi.String("ENTERPRISE"),
		AvailabilityType:    pulumi.String(AvailabilityType.Get(ctx)),
		BackupConfiguration: backupConf,
		IpConfiguration: &sql.DatabaseInstanceSettingsIpConfigurationArgs{
			Ipv4Enabled:    pulumi.Bool(!onlyPrivateIP),
			PrivateNetwork: privateNetwork,
			SslMode:        pulumi.StringPtr(SslMode.Get(ctx)),
		},
	}
	applySQLProtection(ctx, settings)
	return settings
}

// CreateCloudSQL creates a managed Cloud SQL Postgres instance.
func CreateCloudSQL(
	ctx *pulumi.Context,
	configProvider compose.ConfigProvider,
	projectName string,
	serviceName string,
	svc compose.ServiceConfig,
	infra *SharedInfra,
	opt pulumi.ResourceOrInvokeOption,
) (*CloudSQLResult, error) {
	pg := svc.ResolvePostgres(ctx, configProvider, opt)
	if pg == nil {
		return nil, ErrPostgresConfigNil
	}

	tier := cloudSQLTier(svc.GetCPUs(), svc.GetMemoryMiB())

	// Enforce burstable restriction from recipe
	if !AllowBurstable.Get(ctx) && (tier == "db-f1-micro" || tier == "db-g1-small") {
		tier = "db-custom-1-3840"
	}

	backupConf := sqlBackupConfig(ctx)

	databaseVersion := pg.Version.ToStringPtrOutput().ApplyT(func(version *string) string {
		if version == nil {
			return gcpPostgresVersion(0) // default to latest
		}
		v := compose.GetPostgresVersion(*version)
		return gcpPostgresVersion(v)
	}).(pulumi.StringOutput)

	// resourceName(project, config, service, "postgres") in the legacy CD.
	instanceOpts := []pulumi.ResourceOption{
		opt, legacyAlias(legacyResourceName(ctx, projectName, serviceName, "postgres")),
	}
	if infra != nil && infra.ServiceConnection != nil {
		instanceOpts = append(instanceOpts,
			pulumi.DependsOn([]pulumi.Resource{infra.ServiceConnection}))
	}

	var regionInput pulumi.StringPtrInput
	if infra != nil && infra.Region != "" {
		regionInput = pulumi.StringPtr(infra.Region)
	}

	instanceOpts = append(instanceOpts, sqlProtectionOpts(ctx)...)

	settings := sqlSettings(ctx, svc, infra, tier, backupConf)

	instance, err := sql.NewDatabaseInstance(ctx, serviceName, &sql.DatabaseInstanceArgs{
		DatabaseVersion:    databaseVersion,
		Region:             regionInput,
		Settings:           settings,
		DeletionProtection: pulumi.Bool(DeletionProtection.Get(ctx)),
	}, instanceOpts...)
	if err != nil {
		return nil, fmt.Errorf("creating Cloud SQL instance: %w", err)
	}

	// Create user only if a password is explicitly provided as a literal.
	// A nil value (YAML "POSTGRES_PASSWORD:" with no value) means "resolve
	// at runtime from config", and a dynamic (Output) value can't be inspected
	// here — in both cases skip custom user creation and let the default path
	// handle it.
	if pw, _ := compose.StaticEnvValue(svc.Environment["POSTGRES_PASSWORD"]); pw != nil && *pw != "" {
		_, err := sql.NewUser(ctx, serviceName+"-user", &sql.UserArgs{
			Name:     pg.Username,
			Instance: instance.Name,
			Password: pg.Password,
			Type:     pulumi.String("BUILT_IN"),
			// ABANDON alone. Deleting the instance removes its users, so there is nothing here to
			// delete and nothing to leak; the RetainOnDelete that used to sit on top was
			// redundant with the deletion policy, which already suppresses the API call.
			DeletionPolicy: pulumi.String("ABANDON"),
		}, opt, legacyAlias(legacyPlainName(projectName, serviceName, "postgres", "user")))
		if err != nil {
			return nil, fmt.Errorf("creating Cloud SQL user: %w", err)
		}
	}

	// Create database only if explicitly set to a non-default literal name.
	// Same rationale as POSTGRES_PASSWORD above: nil or dynamic is "resolve
	// at runtime", which we treat as "no custom DB requested" for scheduling.
	rawDB, _ := compose.StaticEnvValue(svc.Environment["POSTGRES_DB"])
	if rawDB != nil && *rawDB != "" && *rawDB != compose.DEFAULT_POSTGRES_DB {
		_, err := sql.NewDatabase(ctx, serviceName+"-db", &sql.DatabaseArgs{
			Name:     pg.DBName,
			Instance: instance.Name,
			// ABANDON alone, same reasoning as the user above.
			DeletionPolicy: pulumi.String("ABANDON"),
		}, opt, legacyAlias(legacyPlainName(projectName, serviceName, "postgres", "db")))
		if err != nil {
			return nil, fmt.Errorf("creating Cloud SQL database: %w", err)
		}
	}

	return &CloudSQLResult{
		Instance: instance,
	}, nil
}
