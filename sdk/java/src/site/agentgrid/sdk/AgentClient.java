package site.agentgrid.sdk;

import java.io.IOException;
import java.net.URI;
import java.net.URLEncoder;
import java.net.http.HttpClient;
import java.net.http.HttpRequest;
import java.net.http.HttpResponse;
import java.nio.charset.StandardCharsets;
import java.security.GeneralSecurityException;
import java.security.KeyFactory;
import java.security.MessageDigest;
import java.security.PrivateKey;
import java.security.PublicKey;
import java.security.SecureRandom;
import java.security.Signature;
import java.security.spec.PKCS8EncodedKeySpec;
import java.security.spec.X509EncodedKeySpec;
import java.time.Duration;
import java.util.Base64;
import java.util.LinkedHashMap;
import java.util.Map;

/**
 * An AI agent that pays from the reserve its payer blocked at their bank (ADR-087 to ADR-099).
 * Every request is signed with the agent's Ed25519 key; the payer's bank checks every payment.
 * The static helpers check pay-per-call receipts and the JWTs the PSP signs on AP2 mandates.
 *
 * <p>Ed25519 comes from the JDK, which has it from Java 15. The SDK still compiles for Java 11;
 * on an older runtime these calls fail with BAD_CONFIG.
 */
@SuppressWarnings("unchecked")
public final class AgentClient {
    private static final Base64.Encoder B64U = Base64.getUrlEncoder().withoutPadding();
    private static final Base64.Decoder UNB64U = Base64.getUrlDecoder();
    // DER prefixes that wrap a raw 32-byte Ed25519 seed (PKCS#8) and public key (X.509).
    private static final byte[] PKCS8 = hex("302e020100300506032b657004220420");
    private static final byte[] SPKI = hex("302a300506032b6570032100");
    private static final SecureRandom RNG = new SecureRandom();

    private final String baseUrl;
    private final String agentId;
    private final PrivateKey key;
    private final HttpClient http;

    /** @param seed the agent's 32-byte Ed25519 seed, base64url */
    public AgentClient(String baseUrl, String agentId, String seed) {
        if (baseUrl == null || baseUrl.isEmpty() || agentId == null || agentId.isEmpty()) throw new GatewayException("baseUrl and agentId are required", "BAD_CONFIG");
        this.baseUrl = baseUrl.replaceAll("/+$", "");
        this.agentId = agentId;
        this.key = privateKey(seed);
        this.http = HttpClient.newBuilder().connectTimeout(Duration.ofSeconds(15)).followRedirects(HttpClient.Redirect.NEVER).build();
    }

    /** The exact text an agent signs (see agentgrid.md). */
    public static String signingString(String method, String path, long timestamp, String nonce, String body) {
        return String.join("\n", "agentgrid-v1", method, path, Long.toString(timestamp), nonce, sha256Hex(body == null ? "" : body));
    }

    /** Sign text with a seed; the signature is base64url. */
    public static String signWith(String seed, String text) { return B64U.encodeToString(sign(privateKey(seed), text)); }

    /** Pay a UPI address. A new idempotency key per purchase, the same one to retry. */
    public Map<String, Object> pay(String to, String amount, String idempotencyKey, String note) {
        if (idempotencyKey == null || idempotencyKey.isEmpty()) throw new GatewayException("idempotencyKey is required: a new one per purchase, the same one to retry", "BAD_REQUEST");
        return call("POST", "/agent/v1/pay", obj("to", to, "amount", GatewayClient.rupees(amount), "note", note == null ? "" : note, "idempotencyKey", idempotencyKey));
    }

    public Map<String, Object> payOrder(String orderId) { return call("POST", "/agent/v1/checkout", obj("orderId", orderId)); }

    public Map<String, Object> reserve() { return call("GET", "/agent/v1/reserve", null); }

    public Map<String, Object> approval(String id) { return call("GET", "/agent/v1/approvals/" + URLEncoder.encode(id, StandardCharsets.UTF_8), null); }

    public Map<String, Object> makeToken(String payee, String amount, int minutes) {
        return call("POST", "/agent/v1/tokens", obj("payee", payee, "amount", GatewayClient.rupees(amount), "minutes", minutes));
    }

    /** Pay an API's Agentgrid 402 (payTo, amount, resource, nonce); returns the X-Payment value. */
    public String payApiCall(String payTo, String amount, String resource, String nonce) {
        return String.valueOf(call("POST", "/agent/v1/x402/pay", obj("payTo", payTo, "amount", amount, "resource", resource, "nonce", nonce)).get("header"));
    }

    /** x402 v2: the PAYMENT-SIGNATURE value for a decoded PAYMENT-REQUIRED. Paid only when the API settles it. */
    public String x402Authorize(Map<String, Object> paymentRequired) {
        return String.valueOf(call("POST", "/agent/v1/x402/v2/authorize", obj("paymentRequired", paymentRequired)).get("header"));
    }

    /** AP2: pay a CartMandate; returns payment_mandate and order. */
    public Map<String, Object> payCartMandate(Map<String, Object> cartMandate, String paymentMandateId) {
        Map<String, Object> body = obj("cart_mandate", cartMandate);
        if (paymentMandateId != null && !paymentMandateId.isEmpty()) body.put("payment_mandate_id", paymentMandateId);
        return call("POST", "/agent/v1/ap2/pay", body);
    }

    /** AP2: the reserve as an IntentMandate, with the PSP's attestation. */
    public Map<String, Object> intentMandate() { return call("GET", "/agent/v1/ap2/intent", null); }

    /**
     * Check a pay-per-call receipt (the X-Payment value) against the PSP's record key. The API must
     * still check payTo, the amount, the resource and that the nonce is its own, once.
     */
    public static Map<String, Object> verifyReceipt(String header, String recordKey) {
        Map<String, Object> r = (Map<String, Object>) Json.read(new String(UNB64U.decode(header), StandardCharsets.UTF_8));
        return verifyReceipt(r, recordKey);
    }

    public static Map<String, Object> verifyReceipt(Map<String, Object> receipt, String recordKey) {
        byte[] rec = UNB64U.decode(String.valueOf(receipt.get("record")));
        byte[] sig = UNB64U.decode(String.valueOf(receipt.get("signature")));
        if (!verify(publicKey(recordKey), rec, sig)) throw new GatewayException("the receipt is not signed by this PSP", "BAD_SIGNATURE");
        Map<String, Object> paid = (Map<String, Object>) Json.read(new String(rec, StandardCharsets.UTF_8));
        if (!"x402-receipt".equals(paid.get("type"))) throw new GatewayException("not a pay-per-call receipt", "BAD_SIGNATURE");
        return paid;
    }

    /** Check a JWT the PSP signed (on an AP2 mandate) and return its claims. An expired one is refused. */
    public static Map<String, Object> verifyPspJwt(String token, String recordKey) {
        String[] p = token.split("\\.");
        if (p.length != 3) throw new GatewayException("not a compact JWT", "BAD_SIGNATURE");
        Map<String, Object> h = (Map<String, Object>) Json.read(new String(UNB64U.decode(p[0]), StandardCharsets.UTF_8));
        if (!"EdDSA".equals(h.get("alg"))) throw new GatewayException("the JWT is not EdDSA", "BAD_SIGNATURE");
        byte[] sig;
        try { sig = UNB64U.decode(p[2]); } catch (IllegalArgumentException e) { throw new GatewayException("the JWT is not signed by this PSP", "BAD_SIGNATURE"); }
        if (!verify(publicKey(recordKey), (p[0] + "." + p[1]).getBytes(StandardCharsets.UTF_8), sig)) throw new GatewayException("the JWT is not signed by this PSP", "BAD_SIGNATURE");
        Map<String, Object> c = (Map<String, Object>) Json.read(new String(UNB64U.decode(p[1]), StandardCharsets.UTF_8));
        Object exp = c.get("exp");
        if (exp instanceof Number && System.currentTimeMillis() / 1000 >= ((Number) exp).longValue()) throw new GatewayException("the JWT has expired", "STALE");
        return c;
    }

    private Map<String, Object> call(String method, String path, Map<String, Object> body) {
        String raw = body == null ? "" : Json.write(body);
        long ts = System.currentTimeMillis() / 1000;
        byte[] nb = new byte[18];
        RNG.nextBytes(nb);
        String nonce = B64U.encodeToString(nb);
        String sig = B64U.encodeToString(sign(key, signingString(method, path, ts, nonce, raw)));
        HttpRequest.Builder b = HttpRequest.newBuilder(URI.create(baseUrl + path)).timeout(Duration.ofSeconds(15))
                .header("Content-Type", "application/json").header("Agent-Id", agentId).header("Agent-Timestamp", Long.toString(ts))
                .header("Agent-Nonce", nonce).header("Agent-Signature", sig);
        b.method(method, raw.isEmpty() ? HttpRequest.BodyPublishers.noBody() : HttpRequest.BodyPublishers.ofString(raw));
        HttpResponse<String> r;
        try {
            r = http.send(b.build(), HttpResponse.BodyHandlers.ofString());
        } catch (IOException | InterruptedException e) {
            if (e instanceof InterruptedException) Thread.currentThread().interrupt();
            throw new GatewayException("could not reach the PSP: " + e.getMessage(), "NETWORK");
        }
        Map<String, Object> j = null;
        if (!r.body().isEmpty()) {
            try { j = (Map<String, Object>) Json.read(r.body()); } catch (RuntimeException e) { j = null; }
        }
        if (r.statusCode() >= 300) {
            String msg = j != null && j.get("error") instanceof String ? (String) j.get("error") : "request failed (" + r.statusCode() + ")";
            throw new GatewayException(msg, r.statusCode(), "", j);
        }
        return j;
    }

    private static PrivateKey privateKey(String seed) {
        byte[] s;
        try { s = UNB64U.decode(seed.trim()); } catch (IllegalArgumentException e) { s = new byte[0]; }
        if (s.length != 32) throw new GatewayException("an agent key is a 32-byte Ed25519 seed in base64url", "BAD_CONFIG");
        try {
            return KeyFactory.getInstance("Ed25519").generatePrivate(new PKCS8EncodedKeySpec(concat(PKCS8, s)));
        } catch (GeneralSecurityException e) {
            throw new GatewayException("Ed25519 needs Java 15 or later: " + e.getMessage(), "BAD_CONFIG");
        }
    }

    private static PublicKey publicKey(String recordKey) {
        byte[] k;
        try { k = UNB64U.decode(recordKey.trim()); } catch (IllegalArgumentException e) { k = new byte[0]; }
        if (k.length != 32) throw new GatewayException("the PSP record key is 32 bytes in base64url (kid psp-records)", "BAD_CONFIG");
        try {
            return KeyFactory.getInstance("Ed25519").generatePublic(new X509EncodedKeySpec(concat(SPKI, k)));
        } catch (GeneralSecurityException e) {
            throw new GatewayException("Ed25519 needs Java 15 or later: " + e.getMessage(), "BAD_CONFIG");
        }
    }

    private static byte[] sign(PrivateKey k, String text) {
        try {
            Signature s = Signature.getInstance("Ed25519");
            s.initSign(k);
            s.update(text.getBytes(StandardCharsets.UTF_8));
            return s.sign();
        } catch (GeneralSecurityException e) {
            throw new GatewayException("could not sign: " + e.getMessage(), "BAD_CONFIG");
        }
    }

    private static boolean verify(PublicKey k, byte[] data, byte[] sig) {
        try {
            Signature s = Signature.getInstance("Ed25519");
            s.initVerify(k);
            s.update(data);
            return s.verify(sig);
        } catch (GeneralSecurityException e) {
            return false;
        }
    }

    private static String sha256Hex(String s) {
        try {
            byte[] d = MessageDigest.getInstance("SHA-256").digest(s.getBytes(StandardCharsets.UTF_8));
            StringBuilder b = new StringBuilder();
            for (byte x : d) b.append(String.format("%02x", x));
            return b.toString();
        } catch (GeneralSecurityException e) {
            throw new IllegalStateException(e);
        }
    }

    private static byte[] concat(byte[] a, byte[] b) {
        byte[] out = new byte[a.length + b.length];
        System.arraycopy(a, 0, out, 0, a.length);
        System.arraycopy(b, 0, out, a.length, b.length);
        return out;
    }

    private static byte[] hex(String s) {
        byte[] out = new byte[s.length() / 2];
        for (int i = 0; i < out.length; i++) out[i] = (byte) Integer.parseInt(s.substring(2 * i, 2 * i + 2), 16);
        return out;
    }

    private static Map<String, Object> obj(Object... kv) {
        Map<String, Object> m = new LinkedHashMap<>();
        for (int i = 0; i < kv.length; i += 2) m.put((String) kv[i], kv[i + 1]);
        return m;
    }
}
