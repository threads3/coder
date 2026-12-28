# Public sources

Ask a question in the console or CLI. For a current fact, give the place, time zone and period. For a quotation or policy, identify the authority and ask for a link. A known public URL can be fetched directly. Search is optional.

> Find the go.mod reference on go.dev. Read the section on replace and tell me whether a replacement alone adds a dependency. Link the passage you used.

## Before approving

- **Search** sends the query and search settings to the configured provider. Inspect the text before approving. Do not send credentials, customer records, internal identifiers or unpublished code. A failure never sends the same query to a backup provider.
- **Read** sends an HTTP GET to the public URL, including its path and query. Approving a domain can disclose information in future URLs on that domain. Only same-origin redirects are followed. Coder limits response bytes to 4 MiB and reads extracted HTML text, plain text, JSON or XML. It does not log into sites or run page scripts.
- **Review** the pages read under the answer. A receipt links the final URL and retrieval time to a successful tool result. It records what was read. It cannot establish that every claim follows from the source. A page can be incomplete, outdated, misleading or hostile. Search snippets, substituted results, HTTP errors and rejected requests do not count as fetched sources.
- **Reject** a request to stop further web requests in that turn. The agent can continue unrelated local work. As with other approvals, inspect already running parallel actions separately. A refusal does not revoke earlier disclosures. Start a new request if you want to change the scope.

URLs, text and queries can appear in model context, task history and configured logs. Check them before sharing or transferring a task. The reader treats external content as untrusted. Use deployment network controls for any additional restrictions on outbound traffic.

## Deployment settings

Set these in the environment of the process running the agent, on each local or cloud host that needs them. Restart that process after changing environment variables. No setup is needed to try a public lookup with approval.

| Setting | Behavior |
| --- | --- |
| `CODER_WEB=ask` (default) | Ask for searches and domains outside the configured allowlist. A broad auto-approval mode alone cannot opt in to new destinations. Existing tool denials still apply. |
| `CODER_WEB=off` | Disable both web tools. |
| `CODER_WEB_SEARCH=off` | Allow direct reads subject to policy, disable search. |
| `CODER_WEB_SEARCH=searxng` | Use `THREADS3_SEARXNG_URL`, a fixed operator-configured [SearXNG](https://docs.searxng.org/dev/search_api.html) base URL supporting JSON results. A private instance is possible. Search redirects are disabled. |
| `CODER_WEB_SEARCH=brave` | Use Brave Search with `BRAVE_API_KEY` supplied by the operator. |
| `CODER_WEB_SEARCH=exa` | Send approved queries to the hosted [Exa MCP endpoint](https://exa.ai/mcp) using its search tool. Provider limits apply. |

If no search provider is set, Coder uses an existing SearXNG URL, then a configured Brave key, otherwise Exa. Operator settings can opt in to sending queries without the web-specific prompt. The optional file `<CODER_HOME>/threads3/web-allow.json` can contain the following configuration.

```json
{"domains":["go.dev"],"search_without_approval":false}
```

This exempts reads from `go.dev` from the new-domain prompt. A wildcard such as `*.example.org` includes the base domain. Keep the file outside the task workspace and allow only sites you trust. Browser checks for local artifacts and the shell's `--sandbox-network` flag are separate from these web tools. Enabling a web reader does not grant general shell egress.

## Checking coverage and freshness

For an explicit [acceptance check](acceptance.md), the model can choose a `web` criterion, compare a literal passage in the body and optionally verify a window. For example, this hypothetical two-day check uses the shape of an [Open-Meteo response](https://open-meteo.com/en/docs).

```json
{
  "goal": "Both local calendar days have a low and a high",
  "method": "web",
  "window": {
    "from": "2026-08-01",
    "through": "2026-08-02",
    "dates": "daily.time",
    "fields": ["daily.temperature_2m_min", "daily.temperature_2m_max"]
  }
}
```

A date array must contain each required day exactly once. Each requested column must align with it and contain a nonempty value for each required day. Check units, location and time zone separately. For text without a structured date array, a window only checks the presence of ISO dates. The model can use another method for calendars, time zones and formats that this check cannot express.

For a source with a publication field, `{"published":"metadata.issued","since":"2026-08-01"}` checks an ISO date or RFC 3339 time in the JSON itself. Retrieval time and the HTTP Last-Modified header do not establish publication. Split or truncated JSON cannot satisfy a structured check. Missing or conflicting data should be identified in the answer.
