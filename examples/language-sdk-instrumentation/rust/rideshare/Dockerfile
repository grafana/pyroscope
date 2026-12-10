FROM rust:1-trixie as deps

WORKDIR /usr/src/server
# Copy only files needed for dependency resolution
COPY server/Cargo.toml server/Cargo.lock ./
# Create a dummy main.rs to compile dependencies
RUN mkdir src && \
    echo "fn main() {}" > src/main.rs && \
    cargo build --release && \
    cargo clean --release -p server && \
    rm -rf src

FROM deps as builder
# Now copy the actual source code
COPY server/src ./src
# Build the application
RUN cargo install --profile release --path .

FROM debian:trixie-slim as runtime
RUN apt-get update && apt-get upgrade -y && apt-get install -y --no-install-recommends ca-certificates && rm -rf /var/lib/apt/lists/*
COPY --from=builder /usr/local/cargo/bin/server /usr/local/bin/server
EXPOSE 5000
CMD ["server"]
