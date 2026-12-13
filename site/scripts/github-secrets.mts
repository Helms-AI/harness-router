// GitHub exposes secret names and metadata, never the stored values.
import { execFileSync } from 'node:child_process';

export const cloudflareSecrets = ['CLOUDFLARE_API_TOKEN', 'CLOUDFLARE_ACCOUNT_ID'] as const;

export interface SecretRequest {
  readonly repoRoot: string;
  readonly repoSlug: string;
  readonly actions: readonly string[];
  readonly dependabot: readonly string[];
  readonly vendor: string | null;
}

export interface SecretReport {
  readonly missingActions: readonly string[];
  readonly missingDependabot: readonly string[];
  readonly shadowed: readonly string[];
  readonly inherited: readonly string[];
  readonly vendorMissing: boolean;
}

export type MetadataReader = (path: string, filter: string) => string;

function githubReader(cwd: string): MetadataReader {
  const api = (args: readonly string[]): string => execFileSync('gh', ['api', ...args], {
    cwd,
    encoding: 'utf8',
    stdio: ['ignore', 'pipe', 'pipe'],
  }).trim();
  return (path, filter) => {
    if (filter === '.owner.type') {
      const [, owner, name] = path.split('/');
      if (!owner || !name) throw new Error('Invalid repository.');
      return api([
        'graphql', '-f', 'query=query($owner:String!,$name:String!){repository(owner:$owner,name:$name){owner{__typename}}}',
        '-f', `owner=${owner}`, '-f', `name=${name}`, '--jq', '.data.repository.owner.__typename',
      ]);
    }
    return api([path, '--paginate', '--jq', filter]);
  };
}

function secretNames(read: MetadataReader, path: string): ReadonlySet<string> {
  const names = read(`${path}?per_page=100`, '.secrets[].name').split(/\r?\n/).filter(Boolean);
  if (!names.every(name => /^[A-Z_][A-Z0-9_]*$/i.test(name))) throw new Error('Unexpected secret metadata.');
  return new Set(names.map(name => name.toUpperCase()));
}

/** Limit inheritance to Actions secrets shared with this repository by GitHub. */
export function checkGithubSecrets(request: SecretRequest, read = githubReader(request.repoRoot)): SecretReport {
  if (!/^[a-z0-9-]+\/[a-z0-9_][a-z0-9._-]*$/i.test(request.repoSlug)) throw new Error('Invalid repository.');
  const path = `repos/${request.repoSlug}`;
  const owner = read(path, '.owner.type');
  if (owner !== 'Organization' && owner !== 'User') throw new Error('Unknown repository owner.');
  const local = secretNames(read, `${path}/actions/secrets`);
  const shared = owner === 'Organization'
    ? secretNames(read, `${path}/actions/organization-secrets`)
    : new Set<string>();
  const dependabot = request.dependabot.length
    ? secretNames(read, `${path}/dependabot/secrets`)
    : new Set<string>();
  const available = (name: string): boolean => local.has(name) || shared.has(name);
  return {
    missingActions: request.actions.filter(name => !available(name)),
    missingDependabot: request.dependabot.filter(name => !dependabot.has(name)),
    shadowed: request.actions.filter(name => shared.has(name) && local.has(name)),
    inherited: request.actions.filter(name => shared.has(name) && !local.has(name)),
    vendorMissing: request.vendor !== null && !available(request.vendor),
  };
}
