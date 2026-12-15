package org.example.rideshare;

import java.io.ByteArrayOutputStream;
import java.io.IOException;
import java.net.URI;
import java.net.http.HttpClient;
import java.net.http.HttpRequest;
import java.net.http.HttpResponse;
import java.util.UUID;
import java.util.zip.GZIPOutputStream;

public class PyroscopeClient {

    private final HttpClient http = HttpClient.newHttpClient();
    private final URI pushUri;
    private final String serviceName;

    public PyroscopeClient(String serverAddress, String serviceName) {
        this.pushUri = URI.create(serverAddress + "/push.v1.PusherService/Push");
        this.serviceName = serviceName;
    }

    public void push(byte[] pprof) throws IOException, InterruptedException {
        ProtoWriter series = new ProtoWriter()
                .message(1, label("__name__", "process_cpu"))
                .message(1, label("service_name", serviceName))
                .message(2, new ProtoWriter().bytes(1, gzip(pprof)).string(2, UUID.randomUUID().toString()));
        byte[] body = new ProtoWriter().message(1, series).toByteArray();

        HttpRequest request = HttpRequest.newBuilder(pushUri)
                .header("Content-Type", "application/proto")
                .header("Connect-Protocol-Version", "1")
                .POST(HttpRequest.BodyPublishers.ofByteArray(body))
                .build();
        HttpResponse<String> response = http.send(request, HttpResponse.BodyHandlers.ofString());
        if (response.statusCode() != 200) {
            throw new IOException("push failed with status " + response.statusCode() + ": " + response.body());
        }
    }

    private static ProtoWriter label(String name, String value) {
        return new ProtoWriter().string(1, name).string(2, value);
    }

    private static byte[] gzip(byte[] data) throws IOException {
        ByteArrayOutputStream out = new ByteArrayOutputStream();
        try (GZIPOutputStream gz = new GZIPOutputStream(out)) {
            gz.write(data);
        }
        return out.toByteArray();
    }
}
