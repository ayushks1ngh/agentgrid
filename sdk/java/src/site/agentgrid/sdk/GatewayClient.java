package site.agentgrid.sdk;

import java.io.IOException;
import java.net.URI;
import java.net.URLEncoder;
import java.net.http.HttpClient;
import java.net.http.HttpRequest;
import java.net.http.HttpResponse;
import java.nio.charset.StandardCharsets;
import java.security.MessageDigest;
import java.time.Duration;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import javax.crypto.Mac;
import javax.crypto.spec.SecretKeySpec;

/**
 * Agentgrid gateway server SDK for Java 11+. No dependencies. Use it on your server: it holds your
 * API key and webhook secret. The cases every Agentgrid SDK passes are in sdk/conformance/vectors.json.
 */
public class GatewayClient {
    private final String baseUrl, apiKey, webhookSecret;
    private final HttpClient http;
    /** Pin an API version, like "2026-10-31"; null for the latest. */
    public String version;

    public GatewayClient(String baseUrl, String apiKey, String webhookSecret) {
        if (baseUrl == null || baseUrl.isEmpty()) throw new GatewayException("baseUrl is required", "BAD_CONFIG");
        if (apiKey == null || apiKey.isEmpty()) throw new GatewayException("apiKey is required", "BAD_CONFIG");
        this.baseUrl = baseUrl.replaceAll("/+$", "");
        this.apiKey = apiKey;
        this.webhookSecret = webhookSecret;
        this.http = HttpClient.newBuilder().connectTimeout(Duration.ofSeconds(15)).followRedirects(HttpClient.Redirect.NEVER).build();
    }

    /** "499", "499.5" -> "499.00", "499.50". More than two decimals is refused rather than rounded. */
    public static String rupees(String amount) {
        String s = amount == null ? "" : amount.trim();
        if (!s.matches("\\d+(\\.\\d{1,2})?")) throw new GatewayException("amount must be rupees with at most two decimals, got \"" + amount + "\"", "BAD_AMOUNT");
        String[] p = s.split("\\.", 2);
        String paise = p.length > 1 ? p[1] : "";
        while (paise.length() < 2) paise += "0";
        return p[0] + "." + paise;
    }

    private static String q(String s) { return URLEncoder.encode(s, StandardCharsets.UTF_8).replace("+", "%20"); }

    private static Map<String, Object> obj(Object... kv) {
        Map<String, Object> m = new LinkedHashMap<>();
        for (int i = 0; i < kv.length; i += 2) if (kv[i + 1] != null) m.put((String) kv[i], kv[i + 1]);
        return m;
    }

    @SuppressWarnings("unchecked")
    private Map<String, Object> call(String method, String path, Map<String, Object> body) {
        HttpRequest.Builder b = HttpRequest.newBuilder(URI.create(baseUrl + path)).timeout(Duration.ofSeconds(15)).header("Authorization", "Bearer " + apiKey);
        if (version != null) b.header("OpenUPI-Version", version);
        if (body != null) b.header("Content-Type", "application/json").method(method, HttpRequest.BodyPublishers.ofString(Json.write(body)));
        else b.method(method, HttpRequest.BodyPublishers.noBody());
        HttpResponse<String> r;
        try {
            r = http.send(b.build(), HttpResponse.BodyHandlers.ofString());
        } catch (IOException | InterruptedException e) {
            if (e instanceof InterruptedException) Thread.currentThread().interrupt();
            throw new GatewayException("could not reach the gateway: " + e.getMessage(), "NETWORK");
        }
        Map<String, Object> j = null;
        if (!r.body().isEmpty()) {
            try { j = (Map<String, Object>) Json.read(r.body()); } catch (RuntimeException e) { j = null; }
        }
        if (r.statusCode() >= 300) {
            String msg = j != null && j.get("error") instanceof String ? (String) j.get("error") : "request failed (" + r.statusCode() + ")";
            String code = j != null && j.get("code") instanceof String ? (String) j.get("code") : "";
            throw new GatewayException(msg, r.statusCode(), code, j);
        }
        return j;
    }

    /** Make an order. The same orderId and amount returns the same order, so a retry is safe. */
    public Map<String, Object> createOrder(String orderId, String amount, String note) {
        return call("POST", "/gw/v1/orders", obj("orderId", orderId, "amount", rupees(amount), "note", note));
    }

    /** Read an order by the gateway's id. Confirm a payment here before you ship. */
    public Map<String, Object> getOrder(String id) { return call("GET", "/gw/v1/orders/" + q(id), null); }

    @SuppressWarnings("unchecked")
    public List<Object> listOrders(String status, Integer limit) {
        StringBuilder s = new StringBuilder();
        if (status != null) s.append("status=").append(q(status));
        if (limit != null) s.append(s.length() > 0 ? "&" : "").append("limit=").append(limit);
        return (List<Object>) call("GET", "/gw/v1/orders" + (s.length() > 0 ? "?" + s : ""), null).get("orders");
    }

    public Map<String, Object> cancelOrder(String id) { return call("POST", "/gw/v1/orders/" + q(id) + "/cancel", obj()); }

    /** Needs the shop's UPI PIN, used once and never stored. A null amount refunds what is left. */
    public Map<String, Object> refund(String id, String refundId, String amount, String reason, String pin) {
        return call("POST", "/gw/v1/orders/" + q(id) + "/refunds", obj("refundId", refundId, "amount", amount == null ? null : rupees(amount), "reason", reason, "pin", pin));
    }

    public Map<String, Object> createLink(String linkId, String amount, String note) {
        return call("POST", "/gw/v1/links", obj("linkId", linkId, "amount", rupees(amount), "note", note));
    }

    public Map<String, Object> cancelLink(String id) { return call("POST", "/gw/v1/links/" + q(id) + "/cancel", obj()); }

    public Map<String, Object> resendWebhook(String orderId, String deliveryId) {
        return call("POST", "/gw/v1/orders/" + q(orderId) + "/webhooks/" + q(deliveryId) + "/resend", obj());
    }

    public Map<String, Object> rotateKey(int graceHours) { return call("POST", "/gw/v1/keys/rotate", obj("graceHours", graceHours)); }

    /**
     * Check a webhook and return the event. Pass the RAW body and the two headers. Throws with code
     * BAD_SIGNATURE, STALE or BAD_CONFIG. A valid signature proves who sent it, not that money arrived:
     * confirm with getOrder, and deduplicate on deliveryId.
     */
    @SuppressWarnings("unchecked")
    public Map<String, Object> verifyWebhook(byte[] rawBody, String signature, String timestamp, long toleranceSeconds, long nowSeconds) {
        if (webhookSecret == null || webhookSecret.isEmpty()) throw new GatewayException("webhookSecret is required to verify webhooks", "BAD_CONFIG");
        if (signature == null || signature.isEmpty() || timestamp == null || timestamp.isEmpty()) throw new GatewayException("missing signature headers", "BAD_SIGNATURE");
        byte[] want;
        try {
            Mac mac = Mac.getInstance("HmacSHA256");
            mac.init(new SecretKeySpec(webhookSecret.getBytes(StandardCharsets.UTF_8), "HmacSHA256"));
            mac.update((timestamp + ".").getBytes(StandardCharsets.UTF_8));
            want = mac.doFinal(rawBody);
        } catch (Exception e) {
            throw new GatewayException("could not compute the signature", "BAD_CONFIG");
        }
        byte[] got = hex(signature);
        if (got == null || !MessageDigest.isEqual(got, want)) throw new GatewayException("signature does not match", "BAD_SIGNATURE");
        double ts;
        try { ts = Double.parseDouble(timestamp); } catch (NumberFormatException e) { throw new GatewayException("the webhook timestamp is not a number", "BAD_SIGNATURE"); }
        if (Math.abs(nowSeconds - ts) > toleranceSeconds) throw new GatewayException("the webhook timestamp is too old or too new", "STALE");
        try {
            return (Map<String, Object>) Json.read(new String(rawBody, StandardCharsets.UTF_8));
        } catch (RuntimeException e) {
            throw new GatewayException("the webhook body is not JSON", "BAD_SIGNATURE");
        }
    }

    /** verifyWebhook with a five-minute window and the clock. */
    public Map<String, Object> verifyWebhook(byte[] rawBody, String signature, String timestamp) {
        return verifyWebhook(rawBody, signature, timestamp, 300, System.currentTimeMillis() / 1000);
    }

    private static byte[] hex(String s) {
        if (s.length() % 2 != 0) return null;
        byte[] out = new byte[s.length() / 2];
        for (int i = 0; i < out.length; i++) {
            int hi = Character.digit(s.charAt(2 * i), 16), lo = Character.digit(s.charAt(2 * i + 1), 16);
            if (hi < 0 || lo < 0) return null;
            out[i] = (byte) (hi * 16 + lo);
        }
        return out;
    }
}
