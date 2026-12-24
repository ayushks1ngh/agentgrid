package site.agentgrid.sdk;

import java.util.Map;

/** What a call throws when it fails. */
public class GatewayException extends RuntimeException {
    /** HTTP status, 0 when the request never got an answer. */
    public final int status;
    /** The gateway's code, or BAD_AMOUNT, BAD_SIGNATURE, STALE, BAD_CONFIG, NETWORK. */
    public final String code;
    public final Map<String, Object> body;

    public GatewayException(String message, int status, String code, Map<String, Object> body) {
        super(message);
        this.status = status;
        this.code = code;
        this.body = body;
    }

    public GatewayException(String message, String code) { this(message, 0, code, null); }
}
