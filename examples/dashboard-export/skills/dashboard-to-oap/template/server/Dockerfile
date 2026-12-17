# Built to OAP's SidecarToolbox contract: binds $MCP_PORT, serves MCP at /mcp and
# a health check at /healthz, runs as a numeric non-root user and writes nothing.
FROM node:24-bookworm-slim@sha256:01d566e8d94d8c619591d78652babfccd3c6992a3dffa9ed5ab39e11cf6c70e9
WORKDIR /opt/app
COPY package.json package-lock.json ./
RUN npm ci --omit=dev --ignore-scripts && npm cache clean --force
COPY . .
USER 10001
ENTRYPOINT ["node", "server.mjs"]
