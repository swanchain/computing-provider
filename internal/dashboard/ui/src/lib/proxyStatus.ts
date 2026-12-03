import type { ProxyAccount, ProxyAccountsReport, ProxyInstance } from '../types';

// The one name a proxy goes by everywhere on the page. Two proxies can both
// carry hub traffic (a proxy fronting the operator's own accounts also serves
// the hub when a registered model points at it), so the role alone does not
// tell them apart; the port does.
export function proxyTitle(inst: Pick<ProxyInstance, 'roles' | 'endpoint'>): string {
  const hub = inst.roles.includes('hub');
  const local = inst.roles.includes('local');
  const role = hub && local ? 'Hub and local proxy' : hub ? 'Hub proxy' : 'Local proxy';
  let port = '';
  try { port = new URL(inst.endpoint).port; } catch { /* keep the bare role */ }
  return port ? role + ' :' + port : role;
}

/** Whether value is a time more than ms in the past. */
export function pastBy(value: string | undefined, ms: number) {
  return !!value && Date.now() - Date.parse(value) > ms;
}

export function isPast(value?: string) { return !!value && Date.parse(value) < Date.now(); }
export function providerName(provider?: string) {
  return ({ claude: 'Claude', anthropic: 'Claude', codex: 'Codex' } as Record<string, string>)[provider ?? ''] ?? provider ?? 'Subscription account';
}
export function accountWideCooldown(a: ProxyAccount) {
  return a.unavailable || a.cooldowns.some((c) => !c.model);
}

// What the provider said when the proxy paused this credential. The proxy
// pauses for a rate limit and for a revoked sign-in alike, and those call for
// very different responses: one clears by itself at the retry time.
export function pauseCause(a: ProxyAccount): string | undefined {
  const m = (a.status_message ?? '').toLowerCase();
  if (!m) return undefined;
  if (m.includes('rate_limit') || m.includes('rate limit') || m.includes('too many requests')) return 'rate limited by the provider';
  if (m.includes('overloaded')) return 'provider overloaded';
  if (m.includes('authentication') || m.includes('permission') || m.includes('invalid x-api-key') || m.includes('unauthorized')) return 'rejected by the provider';
  return undefined;
}

export function proxyIssues(report: ProxyAccountsReport | null | undefined): string[] {
  const issues: string[] = [];
  for (const inst of report?.instances ?? []) {
    const label = proxyTitle(inst);
    if (inst.error) { issues.push(label + ': account status unavailable'); continue; }
    if (!inst.accounts.length) issues.push(label + ': no accounts configured');
    else if (inst.accounts.every((a) => a.disabled)) issues.push(label + ': all accounts disabled');
    for (const a of inst.accounts) {
      if (a.disabled) continue;
      const name = label + ' · ' + providerName(a.provider);
      if (isPast(a.expires)) issues.push(name + ': check sign-in; stored token expired');
      else if (accountWideCooldown(a)) issues.push(name + ': temporarily unavailable');
      for (const c of a.cooldowns) {
        if (c.model && inst.models.some((id) => id === c.model || id.split('/').slice(1).join('/') === c.model)) {
          issues.push(name + ': ' + c.model + ' restricted');
        }
      }
      for (const w of a.windows) if (w.used_percent >= 90) issues.push(name + ': ' + w.label + ' usage ' + w.used_percent.toFixed(0) + '%');
    }
  }
  return issues;
}
