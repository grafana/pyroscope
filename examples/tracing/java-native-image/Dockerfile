FROM --platform=$BUILDPLATFORM gradle:9.9.4-jdk25 AS classes

WORKDIR /opt/app
COPY settings.gradle.kts build.gradle.kts ./
COPY src src
RUN gradle installDist --no-daemon


FROM ghcr.io/graalvm/native-image-community:25 AS native

WORKDIR /opt/app
COPY --from=classes /opt/app/build/install/rideshare-native-image/lib lib
RUN native-image --enable-monitoring=jfr -cp "lib/*" -o rideshare org.example.rideshare.Main


FROM debian:13-slim

COPY --from=native /opt/app/rideshare /opt/app/rideshare

EXPOSE 5000

CMD ["/opt/app/rideshare"]
