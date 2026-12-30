## Unreleased
- Add privacy-safe console events for login outcomes, request lifecycle, and media/Arr catalog synchronization duration and record counts.
- Remove the obsolete Sonarr language-profile selector and stop querying or sending the deprecated language-profile API field.
- Store reduced Radarr and Sonarr catalog snapshots and automatically approve matching requests already in their queues.
- Approve requests for movies already present in Radarr after verifying their TMDb ID.
- Update golang.org/x/crypto to v0.62.0.
- Include title slugs when sending approved titles to Radarr and Sonarr, and log sanitized validation fields on rejected requests.
- Preserve selected destination and profile when administrators approve requests; avoid duplicate request descriptions.
- Update Go to 1.27.5 to address standard library security advisories.
- Keep request details readable by placing administrator approval controls on a separate row.
- Update Alpine to 3.25, go-oidc to v3.22.0 and x/crypto to v0.60.0 from the current component review.
- Update Go to 1.27.4 and refresh go-jose, x/crypto and OAuth2 dependencies from the current component review.
- Prevent the local sign-in form from appearing before authentication options load; OIDC-only deployments now show only SSO.
- Update `github.com/go-jose/go-jose/v4` to v4.1.7.
- Include the parent series title in email and Slack download notifications for episodes.
- Keep legacy Emby libraries visible after saving All content settings when Emby supplies its internal server GUID.
- Support separate Emby and Jellyfin connections that can be synchronized into one collection.
- Let administrators hide selected imported libraries from normal users while retaining full administrator access.
- Show duration and average transfer speed for each entry in the administrator download history.
- Acknowledge authenticated Radarr and Sonarr sync webhooks immediately and run the catalog synchronization in the background, preventing reverse-proxy timeouts for large libraries.
- Update the pinned Go toolchain to 1.27.3 to resolve a reachable `crypto/x509` vulnerability.
- Let users hide their own completed, declined, or cancelled requests without removing them from the administrator history.

- Let requesters cancel their own requests while they are awaiting review.

- Show recently added series on the All content dashboard when a new episode is synchronized.

- Update the JOSE dependency to v4.1.6.

- Show newest requests first in both administrator and personal request lists.

- Require three-part semantic-version tags for Docker releases and keep `latest` unchanged for patch releases.

- Use a native progress element for active downloads so the bar remains visible under vloader's strict Content Security Policy.
- Render active-download progress bars from the transferred-byte percentage in every supported browser.
- Record completed and cancelled downloads in the administrator history, including the transferred amount and completion state.
- Refresh the active-download panel and download history independently while the Admin workspace is open.
- Let administrators remove individual download-history entries through an in-page confirmation dialog.

- Use the configured local server timezone for download notifications and update only the active-download panel while it is open.
- Separate the user Requests view from a new administrator workspace that lists every request and shows live download sessions with transferred and remaining bytes.
- Show only the last synchronization time to regular users; keep Emby server and configuration status in the administrator sidebar.
- Add a vloader application icon and anonymized interface previews to the README.

## v0.2.7
- Add Slack Incoming Webhook notifications with separate Email and Slack controls for requests, downloads and newly available titles.
- Email the configured administrator when an authenticated user starts a movie or episode download, including the user, title, type and UTC timestamp.
- Update `golang.org/x/crypto` to v0.58.0.
- Show only the request poster beside each request; remove wide backdrop banners.
- Add an administrator-only Delete button for manually removing any request from the stored list.
- Use an in-page vloader confirmation dialog for manual request deletion instead of the browser confirmation popup.
- Update the pinned Go toolchain to 1.27.2 to resolve reachable standard-library vulnerabilities.
- Add a compact mobile navigation that exposes every library, responsive collection/settings/request layouts, larger touch targets, valid poster controls and lazy-decoded artwork.
- Remove duplicate retained Emby raw metadata from browser catalog responses to reduce transfer and parsing costs on mobile devices while preserving it in server snapshots.
- Add an admin-managed external sync API for Radarr and Sonarr webhooks. Keys are shown once, stored only as SHA-256 hashes and can be revoked from Settings.
- Let administrators select a current Radarr or Sonarr root folder before approval; validate the choice against the service and send it only during approval.
- Let administrators select the live Radarr/Sonarr quality profile and, where provided, Sonarr language profile during request approval; validate selected profile IDs against the target service.
- Remove answered requests from the stored list 14 days after their creation; keep open requests until an administrator responds.
- Reuse the request-search poster in request cards so requester and administrator views show the selected title consistently.

## v0.2.1
- Refresh requests immediately after library sync and match exact titles when Emby omits the requested provider ID, while rejecting conflicting IDs.

## v0.2
- Show complete movie and series posters in request search results, proxied through authenticated vloader endpoints with a strict image-host allowlist.

## v0.1.15
- Add optional Radarr/Sonarr request automation and user-facing title search. Selecting a result creates a pending vloader request; only an administrator approval submits it using the first root folder and profiles returned by the service, while failed or unconfigured integrations leave it pending.
- Use Radarr and Sonarr exclusively for the user request search and request details; remove manual provider entry and TMDb API lookups from the request interface.
- Remove TVDB request artwork, credentials, settings access and attribution from the active application; Radarr and Sonarr now provide all pre-Emby request details.
- Remove obsolete TMDb/TVDB credentials and Radarr/Sonarr root/profile selections from existing settings files during startup.
- Use Emby's `DateCreated` descending order for every library and for the latest dashboard instead of sorting library cards by production year.
- Allow administrators to open the request search and submit test requests while keeping the complete user-request list above the form.

## v0.1.14
- Make All content a latest-updates dashboard for movies and series, newest first; configure its 1–365 day window in Settings (default 14 days).
- Email requesters when an Emby sync first finds their movie or series; use a verified OIDC email claim and prevent duplicate notices on later syncs.

## v0.1.13
- Show wide Emby artwork or TVDB banners on movie and series request cards; configure and store the TVDB API key and optional subscriber PIN in Metadata settings.
- Show TMDb credits once at the bottom of the page and reduce the logo size by 50%.

# Changelog

## v0.1.12
- Enrich IMDb/TMDb requests with cached TMDb posters and title details using an admin-configured API token; bundle and credit the TMDb logo locally.
- Show OIDC `display_name` or `name` in the header and admin request list while keeping authorization tied to stable subjects.
- Add an individual Download button for every episode and use a consistent compact size for all download buttons.
- Link the sidebar version label to GitHub's latest release and mark available updates.
- Refine poster and request-list layouts, including a smaller poster display and the admin-first request list.

## v0.1.11
- Allow OIDC access and administrator roles by verified group claims, including Pocket ID `groups`.
- Add group claim, allowed groups and administrator groups to Settings → Authentication.
- Fix authentication settings saves so they preserve and do not revalidate unrelated Emby connection settings.
- Add an admin-controlled SMTP TLS disable option for trusted plain-SMTP relays, with an explicit in-UI security warning.

## v0.1.10
- Display the configured OIDC callback URL in Settings → Authentication.
- Log failed HTTP requests and relevant persistence, Emby, OIDC and transfer errors to Docker stdout/stderr without recording request query strings or media paths.
- Add an admin-only SMTP test email action to Settings → Email notifications.
- Keep the read-only SMB/NFS media root fixed at `/media`, separate from persistent application state in `/data`.
- Clarify that OIDC allowed subject IDs are `sub` claim values, not scopes or email addresses.

## v0.1.9
- Initial Go/Docker application with dark cinema-style responsive UI.
- Local/OIDC authentication, protected Emby library synchronization, title filters/details and original-file downloads.
- Read-only source mounts, Docker templates, project and security workflows, regression tests and CI.

- Add Build Docker image with caddymgm-style release tags, GHCR verification and GitHub Releases.
- Add scheduled component version checks for Go, Alpine and pinned Go modules with managed update issues.

- Move Docker development sources into vloader/ and update Compose/Actions paths.
- Integrate read-only NFS/SMB startup support into the main image and consolidate all source options in compose-template.yml.

- Translate the WebGUI, accessibility labels, date formatting and API feedback into English.
- Reduce the left navigation text size and add admin-only SMTP email notifications for new title requests.
