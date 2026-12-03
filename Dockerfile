# Cross-builds run only on the builder's native platform.
ARG SOURCE_DATE_EPOCH=0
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
COPY docs/third-party/ /source/docs/third-party/
COPY --from=node-base /usr/local/bin/node /usr/local/bin/node
COPY packaging/notices.mjs /build-tools/
ARG TARGETOS TARGETARCH
ARG FINDER_VERSION=0.9.0
ARG FINDER_REVISION=build-17
RUN export CGO_ENABLED=0 GOOS="$TARGETOS" GOARCH="$TARGETARCH" GOWORK=off && \
    module="$(go list -m)" && \
    go build -mod=readonly -buildvcs=false -trimpath \
      -ldflags="-s -w -buildid= -X ${module}/internal/version.Version=${FINDER_VERSION} -X ${module}/internal/version.CommitSHA=${FINDER_REVISION}" \
      -o /rootfs/app/finder . && node /build-tools/notices.mjs go /notices
RUN install -d -m 0750 -o 1000 -g 1000 /rootfs/storage /rootfs/storage/files && \
    install -d -m 0700 -o 1000 -g 1000 /rootfs/state /rootfs/storage/trash && \
    install -d /rootfs/config /rootfs/usr/share/licenses/alpine && \
    cp /usr/share/common-licenses/GPL-2 /usr/share/common-licenses/MPL-2.0 /rootfs/usr/share/licenses/alpine/

FROM node-base AS source
WORKDIR /source
COPY . .
# Include the exact application build inputs, build scripts and project notices.
RUN mkdir -p /out && tar --sort=name --mtime=@0 --owner=0 --group=0 --numeric-owner \
      --mode='u+rwX,go+rX,go-w' -czf /out/build-source.tar.gz .

FROM alpine:3.23@sha256:469c9ea410b9215eaee7976ba6c0639039b444be8e5d638f7abbada189971eb2
COPY --from=backend /rootfs/ /
COPY --from=web /source/backend/internal/web/dist/ /app/internal/web/dist/
COPY --from=backend /notices/ /usr/share/licenses/web-finder/
COPY --from=web /notices/ /usr/share/licenses/web-finder/
COPY LICENSE NOTICE THIRD-PARTY.md /usr/share/licenses/web-finder/
COPY LICENSES/ /usr/share/licenses/web-finder/LICENSES/
COPY docs/third-party/ /usr/share/licenses/web-finder/docs/third-party/
COPY packaging/swagger-ui/ /usr/share/licenses/web-finder/web/swagger-ui/
COPY packaging/runtime-NOTICE /usr/share/licenses/alpine/NOTICE
COPY --from=source /out/build-source.tar.gz /usr/src/web-finder/
ARG FINDER_VERSION=0.9.0
ARG FINDER_REVISION=build-17
LABEL org.opencontainers.image.title="Web Finder" \
      org.opencontainers.image.version="${FINDER_VERSION}" \
      org.opencontainers.image.revision="${FINDER_REVISION}" \
      org.opencontainers.image.licenses="GPL-3.0-only" \
      org.opencontainers.image.source="https://github.com/makcheunghei/Finder" \
      finder.build="17"
WORKDIR /app
ENV FILEBROWSER_CONFIG=/config/finder.yaml
VOLUME ["/state","/storage"]
USER 1000:1000
EXPOSE 8080
ENTRYPOINT ["/app/finder"]
CMD ["-c","/config/finder.yaml"]
