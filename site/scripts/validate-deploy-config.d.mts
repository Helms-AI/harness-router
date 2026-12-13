export interface DeployCheck {
  check: string;
  ok: boolean;
}

export interface RepositoryConfig {
  repository?: string;
}

export interface ValidateDeployOptions {
  siteDir?: string;
  allowTemplate?: boolean;
  checkSecrets?: boolean;
  skipRulebook?: boolean;
  skipDocs?: boolean;
}

export interface ValidateDeployResult {
  ok: boolean;
  needsConfiguration: boolean;
  needsUserAction: boolean;
  repoRoot: string;
  siteDir: string;
  repoSlug?: string | null;
  pluginName?: string;
  workerName?: string | null;
  customDomain?: string | null;
  missingSecrets: string[];
  missingActionsSecrets: string[];
  missingDependabotSecrets: string[];
  inheritedActionsSecrets: readonly string[];
  shadowedActionsSecrets: readonly string[];
  remediationCommands: string[];
  errors: string[];
  warnings: string[];
  checks: DeployCheck[];
}

export type DeployValidationResult = ValidateDeployResult;
export type RepositoryRoot = string;
export type VendorSecret = 'HELMS_MARKETPLACE_APP_PRIVATE_KEY' | 'APP_PRIVATE_KEY' | null;
export declare function resolveVendorSecret(repoRoot: RepositoryRoot): VendorSecret;
export declare function extractRepoSlug(repoUrlOrRemote: string): string;
export declare function resolveRepoSlug(repoRoot: string, deployCfg?: RepositoryConfig): string;
export declare function parseDependabotSecretRefs(dependabotPath: string): string[];
export declare function validateDeployConfig(options?: ValidateDeployOptions): ValidateDeployResult;
export declare function validateDeployConfigAsync(options?: ValidateDeployOptions): Promise<ValidateDeployResult>;
