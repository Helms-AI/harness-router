import { describe, expect, it } from 'vitest';
import { checkGithubSecrets, cloudflareSecrets, type MetadataReader, type SecretRequest } from '../scripts/github-secrets.mjs';

const request: SecretRequest = {
  repoRoot: '.',
  repoSlug: 'Helms-AI/example',
  actions: cloudflareSecrets,
  dependabot: [],
  vendor: 'HELMS_MARKETPLACE_APP_PRIVATE_KEY',
};

function fixture(local: string, shared: string, owner = 'Organization'): MetadataReader {
  return (path, filter) => {
    const base = `repos/${request.repoSlug}`;
    if (path === base && filter === '.owner.type') return owner;
    expect(filter).toBe('.secrets[].name');
    if (path === `${base}/actions/secrets?per_page=100`) return local;
    if (path === `${base}/actions/organization-secrets?per_page=100` && owner === 'Organization') return shared;
    throw new Error('Unexpected GitHub request.');
  };
}

describe('native GitHub secret checks', () => {
  it('accepts selected organization secrets and leaves unrelated repositories out', () => {
    const result = checkGithubSecrets(request, fixture('', [...cloudflareSecrets, request.vendor].join('\n')));
    expect(result.inherited).toEqual(cloudflareSecrets);
    expect(result.missingActions).toEqual([]);
    expect(result.vendorMissing).toBe(false);
    expect(checkGithubSecrets(request, fixture('', '')).missingActions).toEqual(cloudflareSecrets);
  });

  it('recognizes repository-only credentials without querying a personal organization', () => {
    const result = checkGithubSecrets(request, fixture(cloudflareSecrets.join('\n'), '', 'User'));
    expect(result.missingActions).toEqual([]);
    expect(result.inherited).toEqual([]);
    expect(result.vendorMissing).toBe(true);
  });

  it('reports shadowed credentials and checks Dependabot separately when explicitly configured', () => {
    const read = fixture(cloudflareSecrets[0], cloudflareSecrets.join('\n'));
    const result = checkGithubSecrets({ ...request, dependabot: ['CUSTOM_PACKAGE_TOKEN'] }, (path, filter) =>
      path.endsWith('/dependabot/secrets?per_page=100') ? '' : read(path, filter));
    expect(result.shadowed).toEqual([cloudflareSecrets[0]]);
    expect(result.inherited).toEqual([cloudflareSecrets[1]]);
    expect(result.missingDependabot).toEqual(['CUSTOM_PACKAGE_TOKEN']);
  });

  it('rejects invalid metadata and unknown access instead of reporting success', () => {
    expect(() => checkGithubSecrets(request, fixture('invalid bytes', ''))).toThrow();
    expect(() => checkGithubSecrets(request, () => { throw new Error('Access denied'); })).toThrow();
    expect(() => checkGithubSecrets({ ...request, repoSlug: '../demo' }, fixture('', ''))).toThrow();
  });
});
