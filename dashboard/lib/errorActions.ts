/**
 * What an operator can do about a failed-request cause, by router0 error code
 * (spec/api.md, Errors). The provider message refines a 400 rejection.
 */
export interface ErrorAction { text: string; href?: string }

export function errorAction(code: string, message?: string | null): ErrorAction {
  const m = (message ?? '').toLowerCase();
  switch (code) {
    case 'empty_message':
      return { text: 'The agent sends requests with an empty message (an empty item in a batch?): it should skip them instead of calling the model.' };
    case 'token_budget_exceeded':
      return { text: "Raise or remove the agent's monthly budget, or wait for the 1st (UTC).", href: '/dashboard/tokens' };
    case 'model_not_allowed':
      return { text: "Add the model to the token's allowlist, or fix the model the caller sends.", href: '/dashboard/tokens' };
    case 'insufficient_credits':
      return { text: 'Top up the provider account, raise the key budget, or add a key from another provider.', href: '/dashboard/keys' };
    case 'rate_limited':
      return { text: 'Add keys or another provider that serves this model, or slow the caller down.', href: '/dashboard/keys' };
    case 'model_not_found':
      return { text: 'Check the model name or alias, and that an enabled key serves it.', href: '/dashboard/catalog' };
    case 'invalid_api_key':
      return { text: 'A caller is using a missing or revoked service token.', href: '/dashboard/tokens' };
    case 'capability_not_supported':
      return { text: "The alias does not declare a capability the request needs: add it to the alias or use a plain model.", href: '/dashboard/aliases' };
    case 'all_providers_failed':
      return { text: 'Provider outage, auth or timeout: check the failed attempts below and the key status.', href: '/dashboard/keys' };
    case 'upstream_rejected_request':
      if (m.includes('tool_choice')) return { text: 'The model rejects forced tool use; router0 now relaxes tool_choice to "auto" for it. If this persists, report it.' };
      if (m.includes('temperature') || m.includes('top_p') || m.includes('not supported') || m.includes('deprecated')) {
        return { text: 'The model rejects a request parameter: a router0 compatibility rule is likely missing. Report it with the message.' };
      }
      return { text: "The provider rejected the request as invalid: fix the caller's request (see the message)." };
    default:
      return { text: 'Inspect the failed requests for details.', href: '/dashboard/requests' };
  }
}
