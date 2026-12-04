# Changelog

## 0.1.2 (2026-12-04, unreleased)

### Fixed

- `terraform import` followed by `terraform apply` no longer destroys and recreates the server. `password`, `ssh_key`, `os_id`, `app_slug` (and the new `app` and `ssh_password_login`) are empty in state after an import because the API never returns them; the first apply now records the configured values as an in-place update without touching the server, and the plan after it is empty. Changing these inputs on a server Terraform knows still replaces it. See the import note in the `nocthost_server` docs.
- Creating a server sends an `Idempotency-Key` (one per create, reused on every retry), so the create request is now retried safely on network errors, 5xx, 429 and 409 `in_progress` without ever buying a second server.
- Waiting for `ACTIVE` stops at once on `ERROR`, `SUSPENDED`, `STOPPED`, `DESTROYING`, `DESTROYED` and `ARCHIVED`, keeps waiting on unknown statuses, and tolerates up to 5 failed status reads in a row. If the status cannot be read at all after a successful create, the server is kept in state untainted with a warning instead of being replaced on the next apply.
- Reading a server removes it from state only on 404 (or when it is destroyed); a 5xx or network error is reported and the state is kept.
- Deleting a dedicated server that is still being prepared (409) fails at once with the API's message instead of waiting out the delete timeout. 409 "Already being destroyed" is treated as success.

### Added

- `nocthost_server`: `public_ipv4` (NoctHost Cloud, in place), `ssh_password_login`, `app`, `tags`, `metadata`, `traffic_cap_gb` and `traffic_cap_action` (in place via `PATCH /servers/:id`), computed `ipv6` and `nat` (SSH port and forwarded port range of NoctHost Cloud servers without a public IPv4).
- `nocthost_servers`: optional `tag` filter; items expose `tags`, `ipv6` and `nat`.
- Every request sends `X-NoctHost-Client: terraform/<version>` and `User-Agent: terraform-provider-nocthost/<version>`.

### Changed

- The default endpoint is `https://api.nocthost.com/v1`. An `endpoint` without a path (for example `https://api.nocthost.com`) gets `/v1` appended; an endpoint with a path is used as given.
- API errors carry the API `code` and the `x-request-id`, and all error body shapes of the API are parsed.
- Omitting `os_id` lets the API pick its default image (Ubuntu 22.04, `1743`, on cloud servers); this is now documented.

## 0.1.1 (2026-11-18)

- Docs: current cloud lineup (OVHcloud, Cherry Servers bare metal).

## 0.1.0 (2026-11-17)

- Initial release: `nocthost_server` resource, `nocthost_regions`, `nocthost_gpu_plans`, `nocthost_providers`, `nocthost_servers` and `nocthost_billing` data sources.
