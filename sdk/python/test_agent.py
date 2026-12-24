import json
import unittest

import agentgrid_pay

VECTOR = "agentgrid-v1\nPOST\n/agent/v1/pay\n1700000000\nnonce-0123456789abcdef\n015abd7f5cc57a2dd94b7590f04ad8084273905ee33ec5cebeae62276a97f862"


class AgentTest(unittest.TestCase):
    def test_signing_text_matches_the_psp(self):
        self.assertEqual(agentgrid_pay.agent_signing_string("POST", "/agent/v1/pay", 1700000000, "nonce-0123456789abcdef", b'{"a":1}'), VECTOR)

    def test_receipts_are_checked(self):
        from cryptography.hazmat.primitives.asymmetric import ed25519
        from cryptography.hazmat.primitives import serialization
        psp = ed25519.Ed25519PrivateKey.generate()
        pub = agentgrid_pay._b64u(psp.public_key().public_bytes(serialization.Encoding.Raw, serialization.PublicFormat.Raw))
        rec = json.dumps({"type": "x402-receipt", "payTo": "api@bank", "amount": 50, "nonce": "n1"}).encode()
        good = {"record": agentgrid_pay._b64u(rec), "signature": agentgrid_pay._b64u(psp.sign(rec))}
        self.assertEqual(agentgrid_pay.verify_receipt(good, pub)["nonce"], "n1")
        header = agentgrid_pay._b64u(json.dumps(good).encode())
        self.assertEqual(agentgrid_pay.verify_receipt(header, pub)["amount"], 50)
        forged = dict(good, signature=agentgrid_pay._b64u(ed25519.Ed25519PrivateKey.generate().sign(rec)))
        with self.assertRaises(agentgrid_pay.GatewayError):
            agentgrid_pay.verify_receipt(forged, pub)

    def test_a_key_gives_its_public_half(self):
        seed = agentgrid_pay._b64u(bytes([7]) * 32)
        self.assertEqual(len(agentgrid_pay._unb64u(agentgrid_pay.agent_public_key(seed))), 32)


if __name__ == "__main__":
    unittest.main()


class SharedVectorsTest(unittest.TestCase):
    """ADR-099: the agent cases every SDK shares (sdk/conformance/vectors.json)."""

    def setUp(self):
        import os
        with open(os.path.join(os.path.dirname(__file__), "..", "conformance", "vectors.json")) as f:
            self.v = json.load(f)["agent"]

    def test_signing_receipt_and_jwt(self):
        from cryptography.hazmat.primitives.asymmetric import ed25519
        s = self.v["signing"]
        self.assertEqual(agentgrid_pay.agent_signing_string(s["method"], s["path"], s["timestamp"], s["nonce"], s["body"]), s["string"])
        self.assertEqual(agentgrid_pay.agent_public_key(s["seed"]), s["publicKey"])
        k = ed25519.Ed25519PrivateKey.from_private_bytes(agentgrid_pay._unb64u(s["seed"]))
        self.assertEqual(agentgrid_pay._b64u(k.sign(s["string"].encode())), s["signature"])
        self.assertEqual(agentgrid_pay.verify_receipt(self.v["receipt"]["ok"], self.v["pspRecordKey"])["amount"], 50)
        with self.assertRaises(agentgrid_pay.GatewayError):
            agentgrid_pay.verify_receipt(self.v["receipt"]["tampered"], self.v["pspRecordKey"])
        self.assertEqual(agentgrid_pay.verify_psp_jwt(self.v["jwt"]["ok"], self.v["pspRecordKey"])["sub"], self.v["jwt"]["sub"])
        with self.assertRaises(agentgrid_pay.GatewayError):
            agentgrid_pay.verify_psp_jwt(self.v["jwt"]["tampered"], self.v["pspRecordKey"])

    def test_tools_call_the_client(self):
        class Fake:
            def reserve(self):
                return {"remaining": 100}

            def pay(self, to, amount, key, note=""):
                return {"state": "SUCCESS", "to": to, "key": key}
        tools = {t["name"]: t for t in agentgrid_pay.agent_tools(Fake())}
        self.assertEqual(sorted(tools), ["approval_status", "make_payment_token", "pay", "pay_cart_mandate", "pay_order", "reserve_status"])
        self.assertEqual(tools["reserve_status"]["run"](), {"remaining": 100})
        self.assertEqual(tools["pay"]["run"](to="a@b", amount="1.00", idempotency_key="k")["key"], "k")
        self.assertIn("idempotency_key", tools["pay"]["parameters"]["required"])
