# Parent-owned application route policy for a fixture application.
# Mounted at /etc/caddy/Caddyfile.app and imported by the toolkit Caddyfile.
# Shared edge policy (internal blocks, media/speech/auth/message routes, and the
# (app_proxy) header snippet) remains owned by web-deploy-env/deploy/compose/Caddyfile.

handle /api/* {
	import app_proxy
}

# Hashed Vite assets are immutable only when they exist. A missing asset stays
# a plain 404: it must not fall back to index.html or receive an immutable
# cache header.
handle /assets/* {
	root * /srv/app
	@missing not file {path}
	route {
		respond @missing 404
		header Cache-Control "public, max-age=31536000, immutable"
		file_server
	}
}

# SPA fallback for client-side routes. Deep links receive the index document
# with no-cache so a new deploy is picked up immediately; unknown app routes
# render the client NotFoundView (HTTP 200 by design).
handle {
	root * /srv/app
	header Cache-Control "no-cache"
	try_files {path} /index.html
	file_server
}
