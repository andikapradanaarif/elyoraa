# syntax=docker/dockerfile:1

FROM oven/bun:1.4.5-slim AS builder

WORKDIR /app

COPY package.json bun.lock ./
RUN bun install --frozen-lockfile

COPY . .
RUN bun run build

FROM nginx:1.27-alpine AS runtime

# Only substitute console upstream/proxy variables so nginx variables ($uri, $host, etc.) stay intact.
ENV API_UPSTREAM=http://elyoraa:8081
ENV ADMIN_PROXY_SECRET=""
ENV NGINX_ENVSUBST_FILTER="API_UPSTREAM|ADMIN_PROXY_SECRET"

COPY nginx.conf.template /etc/nginx/templates/default.conf.template
COPY --from=builder /app/dist /usr/share/nginx/html

EXPOSE 80

HEALTHCHECK --interval=15s --timeout=3s --start-period=5s --retries=3 \
	CMD wget -qO- http://127.0.0.1:80/healthz > /dev/null 2>&1 || exit 1
