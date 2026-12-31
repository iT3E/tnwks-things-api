# syntax=docker/dockerfile:1

# ---- build ----
# Base images are pinned by digest; Renovate keeps tag and digest current.
FROM golang:1.27-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS build
WORKDIR /src

# Cache module downloads separately from the source.
COPY go.mod go.sum ./
RUN go mod download

COPY . .
# Static, stripped binary so it runs on the distroless static base below.
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/things-api .

# ---- runtime ----
# distroless static: no shell, no package manager, just the binary + CA certs
# (the CA bundle matters here — we make outbound TLS calls to Stripe and SMTP).
FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
COPY --from=build /out/things-api /things-api
EXPOSE 8080
USER nonroot:nonroot
ENTRYPOINT ["/things-api"]
