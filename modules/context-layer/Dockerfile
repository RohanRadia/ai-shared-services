# L2: base images pinned by index digest (multi-arch). Dependabot (docker) bumps them.
FROM golang:1.27.4-bookworm@sha256:b754301872c53d3dff666ec39e3fae971dc6f5ecd5a9b01fdefabbebb0f59901 AS build

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/context ./cmd/context
# ADR-0016: the one-shot ops binary (r-gate-set/close, notice-selftest). Run only by the two
# ops Cloud Run jobs (command ["/ops"]); the default entrypoint stays /context.
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/ops ./cmd/ops

FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
COPY --from=build /out/context /context
COPY --from=build /out/ops /ops
USER nonroot:nonroot
ENTRYPOINT ["/context"]
