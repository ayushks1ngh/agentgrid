import com.sun.net.httpserver.HttpServer;
import site.agentgrid.sdk.AgentClient;
import site.agentgrid.sdk.GatewayException;
import site.agentgrid.sdk.Json;
import java.net.InetSocketAddress;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.Path;
import java.util.Map;
import java.util.concurrent.atomic.AtomicInteger;

/** The agent cases every SDK shares (sdk/conformance/vectors.json, ADR-099). Needs Java 15+ to run. */
@SuppressWarnings("unchecked")
public class AgentConformance {
    static int failures = 0;

    static void check(boolean ok, String what) {
        if (!ok) { failures++; System.out.println("FAIL " + what); }
    }

    static boolean throwsGateway(Runnable r) {
        try { r.run(); return false; } catch (GatewayException e) { return true; }
    }

    public static void main(String[] args) throws Exception {
        Map<String, Object> v = (Map<String, Object>) ((Map<String, Object>) Json.read(Files.readString(Path.of(args[0])))).get("agent");
        Map<String, Object> s = (Map<String, Object>) v.get("signing");
        String seed = (String) s.get("seed"), key = (String) v.get("pspRecordKey");
        check(AgentClient.signingString((String) s.get("method"), (String) s.get("path"), ((Number) s.get("timestamp")).longValue(), (String) s.get("nonce"), (String) s.get("body")).equals(s.get("string")), "signing string");
        check(AgentClient.signWith(seed, (String) s.get("string")).equals(s.get("signature")), "signature");
        Map<String, Object> receipt = (Map<String, Object>) v.get("receipt");
        check(((Number) AgentClient.verifyReceipt((Map<String, Object>) receipt.get("ok"), key).get("amount")).intValue() == 50, "receipt");
        check(throwsGateway(() -> AgentClient.verifyReceipt((Map<String, Object>) receipt.get("tampered"), key)), "a tampered receipt is refused");
        Map<String, Object> jwt = (Map<String, Object>) v.get("jwt");
        check(AgentClient.verifyPspJwt((String) jwt.get("ok"), key).get("sub").equals(jwt.get("sub")), "jwt");
        check(throwsGateway(() -> AgentClient.verifyPspJwt((String) jwt.get("tampered"), key)), "a tampered JWT is refused");

        // Every request carries a signature: the stub signs nothing, it checks against the vector's key.
        AtomicInteger good = new AtomicInteger();
        String expectedKeyCheck = (String) s.get("publicKey");
        HttpServer srv = HttpServer.create(new InetSocketAddress("127.0.0.1", 0), 0);
        srv.createContext("/", ex -> {
            String body = new String(ex.getRequestBody().readAllBytes(), StandardCharsets.UTF_8);
            String text = AgentClient.signingString(ex.getRequestMethod(), ex.getRequestURI().getPath(), Long.parseLong(ex.getRequestHeaders().getFirst("Agent-Timestamp")), ex.getRequestHeaders().getFirst("Agent-Nonce"), body);
            // Ed25519 is deterministic: the client's signature must equal ours with the same seed.
            if ("agt_1".equals(ex.getRequestHeaders().getFirst("Agent-Id")) && AgentClient.signWith(seed, text).equals(ex.getRequestHeaders().getFirst("Agent-Signature"))) good.incrementAndGet();
            byte[] out = "{\"state\":\"SUCCESS\",\"header\":\"SIG\"}".getBytes(StandardCharsets.UTF_8);
            ex.getResponseHeaders().add("Content-Type", "application/json");
            ex.sendResponseHeaders(200, out.length);
            ex.getResponseBody().write(out);
            ex.close();
        });
        srv.start();
        AgentClient c = new AgentClient("http://127.0.0.1:" + srv.getAddress().getPort(), "agt_1", seed);
        c.pay("shop@bank", "49", "k1", "");
        c.reserve();
        check("SIG".equals(c.x402Authorize(Map.of("x402Version", 2))), "x402 authorize");
        srv.stop(0);
        check(good.get() == 3, "signed requests: " + good.get() + " of 3");
        check(throwsGateway(() -> c.pay("shop@bank", "1", "", "")), "a payment without an idempotency key is refused");
        check(expectedKeyCheck != null, "vector has a public key");

        if (failures > 0) { System.out.println(failures + " agent case(s) failed"); System.exit(1); }
        System.out.println("Java agent: all cases pass");
    }
}
