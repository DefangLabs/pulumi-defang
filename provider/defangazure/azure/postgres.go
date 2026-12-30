package azure

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/DefangLabs/pulumi-defang/provider/common"
	"github.com/DefangLabs/pulumi-defang/provider/compose"
	"github.com/pulumi/pulumi-azure-native-sdk/authorization/v3"
	"github.com/pulumi/pulumi-azure-native-sdk/dbforpostgresql/v3"
	"github.com/pulumi/pulumi-random/sdk/v4/go/random"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
)

var (
	ErrPostgresConfigNil = errors.New("postgres config is nil")
	// Hint rendered via %w wrapping; see CreatePostgresFlexible.
	ErrPostgresPasswordMissing = errors.New("POSTGRES_PASSWORD is required for Azure PostgreSQL Flexible Server")
)

// sanitizePostgresName strips characters invalid in Azure PostgreSQL Flexible Server names
// (only lowercase letters, digits, and hyphens are allowed; 3-63 chars).
// It is applied to Pulumi logical names so that auto-naming produces a valid physical name.
func sanitizePostgresName(name string) string {
	name = strings.ToLower(name)
	var b strings.Builder
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
		}
	}
	s := strings.Trim(b.String(), "-")
	if len(s) > 50 {
		s = strings.Trim(s[:50], "-")
	}
	return s
}

// azurePostgresMajorVersion reduces pg.Version to the bare major-version token
// Azure's Flexible Server API expects (e.g. "18"). pg.Version carries whatever
// the compose layer parsed out of the image tag, which keeps the minor version
// when present (e.g. "18.6" from postgres:18.6-alpine); sent as-is, Azure
// rejects it with a "should be in: []" error. Falls back to the input
// unchanged if it doesn't parse as a version, matching prior behavior.
func azurePostgresMajorVersion(v *string) *string {
	if v == nil {
		return nil
	}
	major := compose.GetPostgresVersion(*v)
	if major == 0 {
		return v
	}
	return pulumi.StringRef(strconv.Itoa(major))
}

type postgresResult struct {
	Server *dbforpostgresql.Server

	// Readiness lists resources that must be fully applied before downstream
	// consumers (Container Apps running migrations, etc.) can safely use the
	// server. Includes the `azure.extensions` allowlist and
	// `require_secure_transport` configurations; without waiting for these, a
	// consumer can connect to the server but fail on CREATE EXTENSION calls.
	Readiness []pulumi.Resource
}

// buildPostgresServerArgs constructs the ServerArgs for an Azure PostgreSQL Flexible Server.
func buildPostgresServerArgs(
	pg *compose.PostgresConfigArgs,
	svc compose.ServiceConfig,
	serviceName, sanitized string,
	infra *SharedInfra,
	ctx *pulumi.Context,
	opts ...pulumi.ResourceOption,
) (*dbforpostgresql.ServerArgs, error) {
	// Pick a SKU that satisfies the compose `deploy.resources.reservations`,
	// constrained to the recipe-selected tier. The picker also returns the
	// tier so Sku.Name and Sku.Tier can never disagree (Azure rejects mismatches).
	skuName, skuTier := postgresFlexibleSku(svc.GetCPUs(), svc.GetMemoryMiB(), PostgresTier.Get(ctx))

	// Backup config
	backupRetention := BackupRetentionDays.Get(ctx)
	geoBackup := dbforpostgresql.GeoRedundantBackupDisabled
	if GeoRedundantBackup.Get(ctx) {
		geoBackup = dbforpostgresql.GeoRedundantBackupEnabled
	}

	// ServerName is a required Azure API parameter (azure-native doesn't
	// auto-generate it) and must be a globally unique DNS label. Use
	// RandomString for the suffix: Pulumi persists it in state so subsequent
	// `up` runs reuse the same name, but a `down` wipes it — the next `up`
	// generates a fresh suffix, which avoids collisions with any server of
	// the same name that Azure might still be releasing after deletion.
	suffix, err := random.NewRandomString(ctx, sanitized+"-server-suffix", &random.RandomStringArgs{
		Length:  pulumi.Int(8),
		Lower:   pulumi.Bool(true),
		Upper:   pulumi.Bool(false),
		Numeric: pulumi.Bool(true),
		Special: pulumi.Bool(false),
	}, opts...)
	if err != nil {
		return nil, fmt.Errorf("creating random server name suffix: %w", err)
	}
	// Postgres Flexible Server names must be 3–63 chars; truncate the prefix
	// so there's room for the "-<8-char suffix>" tail.
	prefix := sanitized
	if len(prefix) > 54 {
		prefix = strings.Trim(prefix[:54], "-")
	}
	serverName := suffix.Result.ApplyT(func(s string) string {
		return prefix + "-" + s
	}).(pulumi.StringOutput)

	// pg.Version is nil when the service has no static image (e.g. built from
	// a Dockerfile, or a dynamic image expression), so guard before calling
	// ToStringPtrOutput on it.
	var version pulumi.StringPtrInput
	if pg.Version != nil {
		version = pg.Version.ToStringPtrOutput().ApplyT(azurePostgresMajorVersion).(pulumi.StringPtrOutput)
	}

	serverArgs := &dbforpostgresql.ServerArgs{
		ResourceGroupName: infra.ResourceGroup.Name,
		ServerName:        serverName.ToStringPtrOutput(),
		Version:           version,
		Tags:              ServiceTags(serviceName),
		Sku: &dbforpostgresql.SkuArgs{
			Name: pulumi.String(skuName),
			Tier: pulumi.String(string(skuTier)),
		},
		Storage: &dbforpostgresql.StorageArgs{
			StorageSizeGB: pulumi.Int(PostgresStorageSizeGB.Get(ctx)),
		},
		Backup: &dbforpostgresql.BackupTypeArgs{
			BackupRetentionDays: pulumi.Int(backupRetention),
			GeoRedundantBackup:  pulumi.String(string(geoBackup)),
		},
		AdministratorLogin: pg.Username,
		AdministratorLoginPassword: pg.Password.ToStringOutput().ApplyT(func(p string) (string, error) {
			if p == "" {
				return "", fmt.Errorf("%w; set it with `defang config set POSTGRES_PASSWORD`", ErrPostgresPasswordMissing)
			}
			return p, nil
		}).(pulumi.StringOutput),
	}

	if HighAvailability.Get(ctx) {
		serverArgs.HighAvailability = &dbforpostgresql.HighAvailabilityArgs{
			Mode: pulumi.String(string(dbforpostgresql.PostgreSqlFlexibleServerHighAvailabilityModeZoneRedundant)),
		}
	}

	// VNet integration: attach to the delegated subnet and private DNS zone when networking is configured.
	if infra.Networking != nil && infra.DNS != nil {
		serverArgs.Network = &dbforpostgresql.NetworkArgs{
			DelegatedSubnetResourceId:   infra.Networking.PostgresSubnet.ID().ToStringOutput().ToStringPtrOutput(),
			PrivateDnsZoneArmResourceId: infra.DNS.PostgresZoneID.ToStringPtrOutput(),
		}
	}

	return serverArgs, nil
}

// postgresServerOpts leaves backup settings alone when the recipe has no opinion on them, so
// ones changed by hand in the Azure portal are not reverted on the next update.
func postgresServerOpts(ctx *pulumi.Context, opt pulumi.ResourceOrInvokeOption) []pulumi.ResourceOption {
	opts := []pulumi.ResourceOption{opt}
	opts = append(opts, common.IgnoreUnlessSet(ctx, []string{"backup.backupRetentionDays"}, BackupRetentionDays)...)
	return append(opts, common.IgnoreUnlessSet(ctx, []string{"backup.geoRedundantBackup"}, GeoRedundantBackup)...)
}

// lockPostgresServer enforces the recipe's deletion-protection opinion. Pulumi deletes the lock
// before the server (it depends on it), so `down` still works.
func lockPostgresServer(
	ctx *pulumi.Context, name string, server *dbforpostgresql.Server, opts ...pulumi.ResourceOption,
) error {
	if !DeletionProtection.Get(ctx) {
		return nil
	}
	if _, err := authorization.NewManagementLockByScope(ctx, name+"-lock", &authorization.ManagementLockByScopeArgs{
		Level:    pulumi.String("CanNotDelete"),
		Notes:    pulumi.String("Defang deletion-protection"),
		LockName: pulumi.String("defang-deletion-protection"),
		Scope:    server.ID().ToStringOutput(),
	}, opts...); err != nil {
		return fmt.Errorf("locking PostgreSQL Flexible Server: %w", err)
	}
	return nil
}

// CreatePostgresFlexible creates an Azure Database for PostgreSQL Flexible Server.
func CreatePostgresFlexible(
	ctx *pulumi.Context,
	configProvider compose.ConfigProvider,
	serviceName string,
	svc compose.ServiceConfig,
	infra *SharedInfra,
	opt pulumi.ResourceOrInvokeOption,
) (*postgresResult, error) {
	pg := svc.ResolvePostgres(ctx, configProvider, opt)
	if pg == nil {
		return nil, ErrPostgresConfigNil
	}

	// Admin credentials
	if pg.Username == pulumi.String("") {
		pg.Username = pulumi.String("postgres")
	}

	// Sanitize the logical name: Azure PostgreSQL server names allow only lowercase
	// letters, digits, and hyphens. StackDir-style names contain slashes etc.
	sanitized := sanitizePostgresName(serviceName)

	serverArgs, err := buildPostgresServerArgs(pg, svc, serviceName, sanitized, infra, ctx, opt)
	if err != nil {
		return nil, err
	}

	server, err := dbforpostgresql.NewServer(ctx, sanitized, serverArgs, postgresServerOpts(ctx, opt)...)
	if err != nil {
		return nil, fmt.Errorf("creating PostgreSQL Flexible Server: %w", err)
	}

	// Children are deliberately parented to the component (via opt), not to the
	// server: changing the parent would alter their URNs and replace live resources.
	serverChildOpts := []pulumi.ResourceOption{opt}

	if err := lockPostgresServer(ctx, sanitized, server, serverChildOpts...); err != nil {
		return nil, err
	}

	// Allowlist extensions. Azure Postgres Flexible Server blocks CREATE EXTENSION
	// unless the extension is listed in the azure.extensions server parameter first.
	// This list mirrors what AWS RDS and GCP Cloud SQL permit by default, restricted
	// to extensions Azure Flexible Server actually supports.
	extensionsCfg, err := dbforpostgresql.NewConfiguration(ctx, "extensions", &dbforpostgresql.ConfigurationArgs{
		ResourceGroupName: infra.ResourceGroup.Name,
		ServerName:        server.Name,
		ConfigurationName: pulumi.String("azure.extensions"),
		Value: pulumi.String(
			"ADDRESS_STANDARDIZER,ADDRESS_STANDARDIZER_DATA_US,AMCHECK," +
				"BLOOM,BTREE_GIN,BTREE_GIST,CITEXT,CUBE,DBLINK,DICT_INT,DICT_XSYN," +
				"EARTHDISTANCE,FUZZYSTRMATCH,HLL,HSTORE,HYPOPG,INTAGG," +
				"INTARRAY,IP4R,ISN,LO,LTREE,ORACLE_FDW,ORAFCE,PAGEINSPECT," +
				"PG_BUFFERCACHE,PG_CRON,PG_FREESPACEMAP,PG_HINT_PLAN,PG_IVM,PGAUDIT," +
				"PGCRYPTO,PGLOGICAL,PG_PARTMAN,PG_PREWARM,PG_REPACK,PG_SQUEEZE," +
				"PG_STAT_STATEMENTS,PGSTATTUPLE,PG_TRGM,PG_VISIBILITY,PLPGSQL,PLV8," +
				"POSTGRES_FDW,POSTGIS,POSTGIS_RASTER,POSTGIS_SFCGAL,POSTGIS_TIGER_GEOCODER," +
				"POSTGIS_TOPOLOGY,PGROUTING,PGROWLOCKS,SSLINFO,TABLEFUNC,TDS_FDW," +
				"TEMPORAL_TABLES,TSM_SYSTEM_ROWS,TSM_SYSTEM_TIME,UNACCENT,UUID-OSSP,VECTOR",
		),
		Source: pulumi.String("user-override"),
	}, serverChildOpts...)
	if err != nil {
		return nil, fmt.Errorf("enabling extensions: %w", err)
	}

	// Allow non-TLS connections. Azure defaults require_secure_transport=ON, which
	// rejects non-SSL clients with "no pg_hba.conf entry ... no encryption". AWS/GCP
	// managed Postgres allow both, and samples (e.g. nextjs-postgres with
	// POSTGRES_SSL=disable) expect the same here. Clients can still negotiate TLS.
	//
	// Azure serializes server-parameter changes — applying two Configurations in
	// parallel yields `ServerIsBusy` on the loser. Sequence this after extensions.
	noTlsOpts := append([]pulumi.ResourceOption{pulumi.DependsOn([]pulumi.Resource{extensionsCfg})}, serverChildOpts...)
	noTlsCfg, err := dbforpostgresql.NewConfiguration(ctx, "no-tls", &dbforpostgresql.ConfigurationArgs{
		ResourceGroupName: infra.ResourceGroup.Name,
		ServerName:        server.Name,
		ConfigurationName: pulumi.String("require_secure_transport"),
		Value:             pulumi.String("OFF"),
		Source:            pulumi.String("user-override"),
	}, noTlsOpts...)
	if err != nil {
		return nil, fmt.Errorf("disabling require_secure_transport: %w", err)
	}

	// Create database if non-default; "postgres" already exists on every new Flexible Server.
	if pg.DBNameStr != "" && pg.DBNameStr != compose.DEFAULT_POSTGRES_DB {
		_, err := dbforpostgresql.NewDatabase(ctx, sanitized, &dbforpostgresql.DatabaseArgs{
			ResourceGroupName: infra.ResourceGroup.Name,
			ServerName:        server.Name,
			DatabaseName:      pg.DBName,
		}, serverChildOpts...)
		if err != nil {
			return nil, fmt.Errorf("creating PostgreSQL database: %w", err)
		}
	}

	// Without VNet, allow Azure services to connect via the firewall (0.0.0.0 rule).
	// With VNet integration, public access is disabled and all traffic is routed through the VNet.
	if infra.Networking == nil {
		_, err = dbforpostgresql.NewFirewallRule(ctx, sanitized, &dbforpostgresql.FirewallRuleArgs{
			ResourceGroupName: infra.ResourceGroup.Name,
			ServerName:        server.Name,
			StartIpAddress:    pulumi.String("0.0.0.0"),
			EndIpAddress:      pulumi.String("0.0.0.0"),
		}, serverChildOpts...)
		if err != nil {
			return nil, fmt.Errorf("creating PostgreSQL firewall rule: %w", err)
		}
	}

	return &postgresResult{
		Server:    server,
		Readiness: []pulumi.Resource{extensionsCfg, noTlsCfg},
	}, nil
}
