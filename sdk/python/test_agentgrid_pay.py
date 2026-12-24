import json
import os
import threading
import unittest
from http.server import BaseHTTPRequestHandler, HTTPServer

import agentgrid_pay

V = json.load(open(os.path.join(os.path.dirname(__file__), "..", "conformance", "vectors.json")))


class Stub(BaseHTTPRequestHandler):
    seen = []

    def _do(self):
        n = int(self.headers.get("Content-Length") or 0)
        body = json.loads(self.rfile.read(n)) if n else None
        Stub.seen.append({"method": self.command, "path": self.path, "auth": self.headers.get("Authorization"), "body": body})
        out = json.dumps({"orders": [], "links": [], "keys": [], "webhooks": []}).encode()
        if self.path.startswith("/fail"):
            self.send_response(409)
            out = json.dumps({"error": "nope", "code": "ORDER_AMOUNT_MISMATCH"}).encode()
        else:
            self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.end_headers()
        self.wfile.write(out)

    do_GET = do_POST = _do

    def log_message(self, *a):
        pass


class Conformance(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.srv = HTTPServer(("127.0.0.1", 0), Stub)
        threading.Thread(target=cls.srv.serve_forever, daemon=True).start()
        cls.gw = agentgrid_pay.GatewayClient("http://127.0.0.1:%d" % cls.srv.server_port, "k", webhook_secret=V["webhooks"]["secret"])

    @classmethod
    def tearDownClass(cls):
        cls.srv.shutdown()

    def test_amounts(self):
        for given, want in V["rupees"]["ok"]:
            self.assertEqual(agentgrid_pay.to_rupees(given), want)
        for bad in V["rupees"]["bad"]:
            with self.assertRaises(agentgrid_pay.GatewayError) as e:
                agentgrid_pay.to_rupees(bad)
            self.assertEqual(e.exception.code, "BAD_AMOUNT", bad)

    def test_requests(self):
        g = self.gw
        for c in V["requests"]:
            a = c["args"]
            {
                "createOrder": lambda: g.create_order(a["orderId"], a["amount"], note=a.get("note")),
                "getOrder": lambda: g.get_order(a["id"]),
                "listOrders": lambda: g.list_orders(status=a.get("status"), limit=a.get("limit")),
                "cancelOrder": lambda: g.cancel_order(a["id"]),
                "refund": lambda: g.refund(a["id"], a["refundId"], a["pin"], amount=a.get("amount")),
                "createLink": lambda: g.create_link(a["linkId"], a["amount"]),
                "cancelLink": lambda: g.cancel_link(a["id"]),
                "resendWebhook": lambda: g.resend_webhook(a["orderId"], a["deliveryId"]),
                "rotateKey": lambda: g.rotate_key(a.get("graceHours")),
            }[c["call"]]()
            got = Stub.seen.pop()
            self.assertEqual(got["method"], c["method"], c["call"])
            self.assertEqual(got["path"], c["path"], c["call"])
            self.assertEqual(got["auth"], "Bearer k")
            if "body" in c:
                self.assertEqual(got["body"], c["body"], c["call"])

    def test_webhooks(self):
        for c in V["webhooks"]["cases"]:
            h = {"X-Gateway-Timestamp": c["timestamp"]}
            if c["signature"]:
                h["X-Gateway-Signature-V2"] = c["signature"]
            if c.get("ok"):
                self.assertEqual(self.gw.verify_webhook(c["body"].encode(), h, now=c["now"])["deliveryId"], "d1")
            else:
                with self.assertRaises(agentgrid_pay.GatewayError) as e:
                    self.gw.verify_webhook(c["body"].encode(), h, now=c["now"])
                self.assertEqual(e.exception.code, c["error"], c["name"])

    def test_errors_carry_the_gateways_code(self):
        with self.assertRaises(agentgrid_pay.GatewayError) as e:
            self.gw._call("POST", "/fail", {})
        self.assertEqual((e.exception.status, e.exception.code), (409, "ORDER_AMOUNT_MISMATCH"))


if __name__ == "__main__":
    unittest.main()
