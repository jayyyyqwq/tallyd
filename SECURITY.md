# Security

Report vulnerabilities privately through GitHub's "Report a vulnerability"
button on the Security tab, not in a public issue.

tallyd has no authentication. Run it behind something that authenticates
callers, and do not expose it to the internet as it is. The hash chain makes
tampering detectable, not impossible: see "Known limitations" in the README.

The database URL is read from the environment or a local `.env` that is
git-ignored. Never put real credentials in `.env.example`.
