# Architecture

- cmd/vloader: process entrypoint.
- internal/app: HTTP routing, local/OIDC authentication, settings, Emby synchronization and download transport.
- internal/app/web: embedded HTML, CSS and JavaScript; no CDN or frontend build required.
- /data: private settings.json, catalog.json, arr-catalog.json, wishes.json and download history, atomically persisted in the data volume.
- /media: separate read-only media root from bind mount, NFS or SMB. Never mount media over /data.

The source and Docker build context are under vloader/; Compose deployment files remain in the repository root. The main image includes NFS/CIFS mount helpers; optional startup mounts precede privilege drop to UID/GID 10001.

The browser calls only vloader. vloader authenticates all catalog, settings, image and download calls. Emby libraries are copied with source IDs; items retain original ParentId and gain LibraryId for catalog filtering. Failed synchronization leaves the prior snapshot intact. Image requests use the same authenticated API proxy. Downloads stream either from Emby or through an os.Root-contained file handle, with file-range support for mounted sources. A season download starts a distinct browser download for each episode.

Settings updates and sync are serialized. Readers use a mutex for snapshot publication. Catalogs are bound to the source URL so changing servers cannot serve old IDs against a new server. The Radarr and Sonarr snapshot retains provider IDs, titles, monitoring state and file or episode counts while omitting paths, credentials and full provider responses. A fresh snapshot can automatically approve a matching request already present in either service. Failed service syncs retain the last successful snapshot. Request metadata is fetched from the configured service server-side and cached in memory; credentials are never exposed to browser code.
