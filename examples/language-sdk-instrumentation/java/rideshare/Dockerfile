FROM --platform=$BUILDPLATFORM sapmachine:21-jdk-headless AS builder

WORKDIR /opt/app

RUN apt-get update && apt-get install ca-certificates -y && update-ca-certificates 

COPY gradlew .
COPY gradle gradle
RUN ./gradlew

COPY build.gradle.kts settings.gradle.kts ./
RUN ./gradlew dependencies --no-daemon

COPY src src
RUN ./gradlew assemble --no-daemon

FROM gcr.io/distroless/java21-debian12:latest

ENV PYROSCOPE_APPLICATION_NAME=rideshare.java.push.app
ENV PYROSCOPE_FORMAT=jfr
ENV PYROSCOPE_PROFILING_INTERVAL=10ms
ENV PYROSCOPE_PROFILER_EVENT=itimer
ENV PYROSCOPE_PROFILER_LOCK=10ms
ENV PYROSCOPE_PROFILER_ALLOC=512k
ENV PYROSCOPE_UPLOAD_INTERVAL=15s
ENV PYROSCOPE_LOG_LEVEL=debug
ENV PYROSCOPE_SERVER_ADDRESS=http://localhost:4040
ENV RIDESHARE_LISTEN_PORT=5000
EXPOSE 5000

WORKDIR /opt/app

# Distroless has no shell, so the launch command cannot interpolate
# RIDESHARE_LISTEN_PORT into -Dserver.port. Spring Boot reads this file from the
# working directory and resolves the placeholder from the environment instead,
# keeping the RIDESHARE_LISTEN_PORT contract the deployment infra relies on.
COPY application.properties /opt/app/application.properties

COPY --from=builder /opt/app/build/libs/rideshare-1.0-SNAPSHOT.jar /opt/app/build/libs/rideshare-1.0-SNAPSHOT.jar

ADD https://github.com/grafana/pyroscope-java/releases/download/v2.9.2/pyroscope.jar /opt/app/pyroscope.jar

ENTRYPOINT ["java", "-javaagent:pyroscope.jar", "-jar", "./build/libs/rideshare-1.0-SNAPSHOT.jar"]
