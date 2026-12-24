import com.sun.net.httpserver.HttpServer;
import site.agentgrid.sdk.GatewayClient;
import site.agentgrid.sdk.GatewayException;
import site.agentgrid.sdk.Json;
import java.net.InetSocketAddress;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.Path;
import java.util.List;
import java.util.Map;
import java.util.Objects;

/** Runs the shared conformance cases (sdk/conformance/vectors.json) against the Java SDK. No test library. */
@SuppressWarnings("unchecked")
public class Conformance {
    static int failures = 0;

    static void check(boolean ok, String what) {
        if (!ok) { failures++; System.out.println("FAIL " + what); }
    }

    static String s(Map<String, Object> m, String k) { Object v = m.get(k); return v == null ? null : String.valueOf(v); }

    public static void main(String[] args) throws Exception {
        Map<String, Object> v = (Map<String, Object>) Json.read(Files.readString(Path.of(args[0])));

        Map<String, Object> rupees = (Map<String, Object>) v.get("rupees");
        for (Object o : (List<Object>) rupees.get("ok")) {
            List<Object> c = (List<Object>) o;
            String in = c.get(0) instanceof String ? (String) c.get(0) : String.valueOf(((Number) c.get(0)).longValue());
            check(GatewayClient.rupees(in).equals(c.get(1)), "rupees " + in);
        }
        for (Object bad : (List<Object>) rupees.get("bad")) {
            try { GatewayClient.rupees((String) bad); check(false, "accepted " + bad); } catch (GatewayException e) { check(e.code.equals("BAD_AMOUNT"), "code for " + bad); }
        }

        final String[] seen = new String[3];
        HttpServer srv = HttpServer.create(new InetSocketAddress("127.0.0.1", 0), 0);
        srv.createContext("/", ex -> {
            seen[0] = ex.getRequestMethod();
            seen[1] = ex.getRequestURI().getRawPath() + (ex.getRequestURI().getRawQuery() == null ? "" : "?" + ex.getRequestURI().getRawQuery());
            seen[2] = new String(ex.getRequestBody().readAllBytes(), StandardCharsets.UTF_8);
            byte[] out = "{\"orders\":[]}".getBytes(StandardCharsets.UTF_8);
            ex.getResponseHeaders().add("Content-Type", "application/json");
            ex.sendResponseHeaders(200, out.length);
            ex.getResponseBody().write(out);
            ex.close();
        });
        srv.start();
        GatewayClient g = new GatewayClient("http://127.0.0.1:" + srv.getAddress().getPort(), "k", null);
        for (Object o : (List<Object>) v.get("requests")) {
            Map<String, Object> c = (Map<String, Object>) o, a = (Map<String, Object>) c.get("args");
            switch ((String) c.get("call")) {
                case "createOrder": g.createOrder(s(a, "orderId"), s(a, "amount"), s(a, "note")); break;
                case "getOrder": g.getOrder(s(a, "id")); break;
                case "listOrders": g.listOrders(s(a, "status"), a.get("limit") == null ? null : ((Number) a.get("limit")).intValue()); break;
                case "cancelOrder": g.cancelOrder(s(a, "id")); break;
                case "refund": g.refund(s(a, "id"), s(a, "refundId"), s(a, "amount"), s(a, "reason"), s(a, "pin")); break;
                case "createLink": g.createLink(s(a, "linkId"), s(a, "amount"), s(a, "note")); break;
                case "cancelLink": g.cancelLink(s(a, "id")); break;
                case "resendWebhook": g.resendWebhook(s(a, "orderId"), s(a, "deliveryId")); break;
                case "rotateKey": g.rotateKey(((Number) a.get("graceHours")).intValue()); break;
                default: check(false, "unknown call " + c.get("call"));
            }
            check(seen[0].equals(c.get("method")) && seen[1].equals(c.get("path")), c.get("call") + ": " + seen[0] + " " + seen[1]);
            if (c.get("body") != null) check(Objects.equals(Json.read(seen[2]), c.get("body")), c.get("call") + " body " + seen[2]);
        }
        srv.stop(0);

        Map<String, Object> w = (Map<String, Object>) v.get("webhooks");
        GatewayClient hooks = new GatewayClient("http://x", "k", (String) w.get("secret"));
        for (Object o : (List<Object>) w.get("cases")) {
            Map<String, Object> c = (Map<String, Object>) o;
            byte[] body = ((String) c.get("body")).getBytes(StandardCharsets.UTF_8);
            long now = ((Number) c.get("now")).longValue();
            try {
                Map<String, Object> ev = hooks.verifyWebhook(body, (String) c.get("signature"), (String) c.get("timestamp"), 300, now);
                check(Boolean.TRUE.equals(c.get("ok")) && "d1".equals(ev.get("deliveryId")), "webhook " + c.get("name") + " was accepted");
            } catch (GatewayException e) {
                check(e.code.equals(c.get("error")), "webhook " + c.get("name") + ": " + e.code);
            }
        }
        System.out.println(failures == 0 ? "PASS" : failures + " FAILED");
        System.exit(failures == 0 ? 0 : 1);
    }
}
