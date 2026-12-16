# The @pyroscope/nodejs SDK ships prebuilt glibc binaries, so both stages stay
# on Debian/glibc. gcr.io/distroless/nodejs*-debian12 is glibc-based, so the
# prebuilt addon copied from the build stage loads unchanged.
FROM node:24-trixie-slim AS build

WORKDIR /app
COPY package.json yarn.lock .npmrc .yarnrc .
RUN yarn install
COPY index.js .

FROM gcr.io/distroless/nodejs24-debian12

WORKDIR /app
COPY --from=build /app/node_modules ./node_modules
COPY --from=build /app/index.js ./index.js
COPY --from=build /app/package.json ./package.json

ENV DEBUG=pyroscope
ENV PYROSCOPE_WALL_COLLECT_CPU_TIME=true
CMD ["index.js"]
