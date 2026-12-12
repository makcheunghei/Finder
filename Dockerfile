# Both compiler stages run on the build host, including for an arm64 target.
FROM --platform=$BUILDPLATFORM node:24.22.3-bookworm-slim@sha256:dc26ae92c9fb15cf6b1d63e20f0944b2efe0f115b20e00be48fb23fceb061c54 AS node-base
FROM node-base AS web
WORKDIR /source/frontend-finder
COPY frontend-finder/package*.json ./
RUN npm ci --no-audit --no-fund
COPY frontend-finder/ ./
COPY apps/apple/FinderApp/Assets.xcassets/ /source/apps/apple/FinderApp/Assets.xcassets/
COPY packaging/notices.mjs packaging/vite-notices.mjs /build-tools/
RUN mv vite.config.mjs vite.application.mjs && cp /build-tools/vite-notices.mjs vite.config.mjs && \
    npm run build && node /build-tools/notices.mjs web /notices && \
    chmod -R a+rX /source/backend/internal/web/dist /notices

FROM --platform=$BUILDPLATFORM golang:1.27.3-bookworm@sha256:dc0963f32053e4bc451d24d87e3892d42d01021b61f093e98eb95c0352bb84b0 AS backend
WORKDIR /source/backend
COPY backend/go.mod backend/go.sum ./
RUN go mod download && go mod verify
COPY backend/ ./
COPY --from=node-base /usr/local/bin/node /usr/local/bin/node
COPY packaging/notices.mjs /build-tools/
ARG TARGETOS TARGETARCH
RUN export CGO_ENABLED=0 GOOS="$TARGETOS" GOARCH="$TARGETARCH" GOWORK=off && \
    go build -mod=readonly -buildvcs=false -trimpath -ldflags="-s -w" -o /out/finder ./cmd/finder && \
    node /build-tools/notices.mjs go /notices

FROM scratch
ARG FINDER_REVISION=build-23
LABEL org.opencontainers.image.title="Web Finder" \
      org.opencontainers.image.version="0.10.0" \
      org.opencontainers.image.revision="${FINDER_REVISION}" \
      org.opencontainers.image.source="https://github.com/makcheunghei/Finder" \
      finder.build="23"
COPY --from=backend /out/finder /finder
COPY --from=web /source/backend/internal/web/dist/ /web/
COPY --from=backend /notices/ /usr/share/licenses/web-finder/
COPY --from=web /notices/ /usr/share/licenses/web-finder/
COPY LICENSE NOTICE THIRD-PARTY.md /usr/share/licenses/web-finder/
COPY LICENSES/ /usr/share/licenses/web-finder/LICENSES/
USER 1000:1000
EXPOSE 8080
HEALTHCHECK --interval=10s --timeout=4s --retries=5 CMD ["/finder", "-healthcheck", "http://127.0.0.1:8080/health"]
ENTRYPOINT ["/finder"]
CMD ["-config", "/config/finder.json", "-web-dist", "/web"]
