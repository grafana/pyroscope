FROM rust:1-alpine AS deps

# Alpine's Rust toolchain targets x86_64-unknown-linux-musl, which links
# statically by default, so the binary runs on a distroless/static base with no
# shared libraries. aws-lc-sys (the rustls crypto provider) is C, so it needs a
# C/C++ toolchain, cmake, and perl to build against musl.
RUN apk add --no-cache musl-dev cmake make gcc g++ perl

WORKDIR /usr/src/server
# Copy only files needed for dependency resolution
COPY server/Cargo.toml server/Cargo.lock ./
# Create a dummy main.rs to compile dependencies
RUN mkdir src && \
    echo "fn main() {}" > src/main.rs && \
    cargo build --release && \
    cargo clean --release -p server && \
    rm -rf src

FROM deps AS builder
# Now copy the actual source code
COPY server/src ./src
# Build the application
RUN cargo install --profile release --path .

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=builder /usr/local/cargo/bin/server /usr/local/bin/server
EXPOSE 5000
CMD ["server"]
