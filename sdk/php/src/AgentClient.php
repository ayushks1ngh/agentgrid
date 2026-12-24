<?php

declare(strict_types=1);

namespace Agentgrid;

/**
 * An AI agent that pays from the reserve its payer blocked at their bank (ADR-087 to ADR-099).
 * Every request is signed with the agent's Ed25519 key (ext-sodium, bundled with PHP); the payer's
 * bank checks every payment. The static helpers check pay-per-call receipts and the JWTs the PSP
 * signs on AP2 mandates.
 */
final class AgentClient
{
    private string $baseUrl;
    private string $secretKey;
    /** @var callable|null fn(string $method, string $url, array $headers, ?string $body): array{0:int,1:string} */
    private $transport;

    /**
     * @param string $seed the agent's 32-byte Ed25519 seed, base64url
     * @param callable|null $transport for tests: replaces the HTTP call
     */
    public function __construct(string $baseUrl, private string $agentId, string $seed, private float $timeout = 15.0, ?callable $transport = null)
    {
        if ($baseUrl === '' || $agentId === '') {
            throw new GatewayException('baseUrl and agentId are required', 0, 'BAD_CONFIG');
        }
        if (!function_exists('sodium_crypto_sign_seed_keypair')) {
            throw new GatewayException('agent signing needs the sodium extension', 0, 'BAD_CONFIG');
        }
        $raw = self::unb64u($seed);
        if (strlen($raw) !== SODIUM_CRYPTO_SIGN_SEEDBYTES) {
            throw new GatewayException('an agent key is a 32-byte Ed25519 seed in base64url', 0, 'BAD_CONFIG');
        }
        $this->secretKey = sodium_crypto_sign_secretkey(sodium_crypto_sign_seed_keypair($raw));
        $this->baseUrl = rtrim($baseUrl, '/');
        $this->transport = $transport;
    }

    /** The exact text an agent signs (see agentgrid.md). */
    public static function signingString(string $method, string $path, int $timestamp, string $nonce, string $body): string
    {
        return implode("\n", ['agentgrid-v1', $method, $path, (string) $timestamp, $nonce, hash('sha256', $body)]);
    }

    /** The public half of a seed, base64url, to give the payer at registration. */
    public static function publicKeyOf(string $seed): string
    {
        return self::b64u(sodium_crypto_sign_publickey(sodium_crypto_sign_seed_keypair(self::unb64u($seed))));
    }

    /** Sign text with a seed; the signature is base64url. */
    public static function signWith(string $seed, string $text): string
    {
        return self::b64u(sodium_crypto_sign_detached($text, sodium_crypto_sign_secretkey(sodium_crypto_sign_seed_keypair(self::unb64u($seed)))));
    }

    /** Pay a UPI address. A new idempotency key per purchase, the same one to retry. */
    public function pay(string $to, string|int|float $amount, string $idempotencyKey, string $note = ''): array
    {
        if ($idempotencyKey === '') {
            throw new GatewayException('idempotencyKey is required: a new one per purchase, the same one to retry', 0, 'BAD_REQUEST');
        }
        return $this->call('POST', '/agent/v1/pay', ['to' => $to, 'amount' => GatewayClient::toRupees($amount), 'note' => $note, 'idempotencyKey' => $idempotencyKey]);
    }

    public function payOrder(string $orderId): array
    {
        return $this->call('POST', '/agent/v1/checkout', ['orderId' => $orderId]);
    }

    public function reserve(): array
    {
        return $this->call('GET', '/agent/v1/reserve');
    }

    public function approval(string $id): array
    {
        return $this->call('GET', '/agent/v1/approvals/' . rawurlencode($id));
    }

    public function makeToken(string $payee, string|int|float $amount, int $minutes = 15): array
    {
        return $this->call('POST', '/agent/v1/tokens', ['payee' => $payee, 'amount' => GatewayClient::toRupees($amount), 'minutes' => $minutes]);
    }

    /** Pay an API's Agentgrid 402 (payTo, amount, resource, nonce); returns the X-Payment value. */
    public function payApiCall(string $payTo, string $amount, string $resource, string $nonce): string
    {
        return (string) $this->call('POST', '/agent/v1/x402/pay', ['payTo' => $payTo, 'amount' => $amount, 'resource' => $resource, 'nonce' => $nonce])['header'];
    }

    /** x402 v2: the PAYMENT-SIGNATURE value for a decoded PAYMENT-REQUIRED. Paid only when the API settles it. */
    public function x402Authorize(array $paymentRequired): string
    {
        return (string) $this->call('POST', '/agent/v1/x402/v2/authorize', ['paymentRequired' => $paymentRequired])['header'];
    }

    /** AP2: pay a CartMandate; returns ['payment_mandate' => …, 'order' => …]. */
    public function payCartMandate(array $cartMandate, string $paymentMandateId = ''): array
    {
        $body = ['cart_mandate' => $cartMandate];
        if ($paymentMandateId !== '') {
            $body['payment_mandate_id'] = $paymentMandateId;
        }
        return $this->call('POST', '/agent/v1/ap2/pay', $body);
    }

    /** AP2: the reserve as an IntentMandate, with the PSP's attestation. */
    public function intentMandate(): array
    {
        return $this->call('GET', '/agent/v1/ap2/intent');
    }

    /**
     * Check a pay-per-call receipt (the X-Payment value or the decoded array) against the PSP's
     * record key. The API must still check payTo, the amount, the resource and its own nonce, once.
     */
    public static function verifyReceipt(string|array $receipt, string $recordKey): array
    {
        $r = is_string($receipt) ? json_decode(self::unb64u($receipt), true, flags: JSON_THROW_ON_ERROR) : $receipt;
        $rec = self::unb64u((string) ($r['record'] ?? ''));
        $sig = self::unb64u((string) ($r['signature'] ?? ''));
        if (strlen($sig) !== SODIUM_CRYPTO_SIGN_BYTES || !sodium_crypto_sign_verify_detached($sig, $rec, self::pspKey($recordKey))) {
            throw new GatewayException('the receipt is not signed by this PSP', 0, 'BAD_SIGNATURE');
        }
        $paid = json_decode($rec, true);
        if (!is_array($paid) || ($paid['type'] ?? '') !== 'x402-receipt') {
            throw new GatewayException('not a pay-per-call receipt', 0, 'BAD_SIGNATURE');
        }
        return $paid;
    }

    /** Check a JWT the PSP signed (on an AP2 mandate) and return its claims. An expired one is refused. */
    public static function verifyPspJwt(string $token, string $recordKey): array
    {
        $parts = explode('.', $token);
        if (count($parts) !== 3) {
            throw new GatewayException('not a compact JWT', 0, 'BAD_SIGNATURE');
        }
        $h = json_decode(self::unb64u($parts[0]), true);
        if (!is_array($h) || ($h['alg'] ?? '') !== 'EdDSA') {
            throw new GatewayException('the JWT is not EdDSA', 0, 'BAD_SIGNATURE');
        }
        $sig = self::unb64u($parts[2]);
        if (strlen($sig) !== SODIUM_CRYPTO_SIGN_BYTES || !sodium_crypto_sign_verify_detached($sig, $parts[0] . '.' . $parts[1], self::pspKey($recordKey))) {
            throw new GatewayException('the JWT is not signed by this PSP', 0, 'BAD_SIGNATURE');
        }
        $c = json_decode(self::unb64u($parts[1]), true);
        if (!is_array($c)) {
            throw new GatewayException("the JWT's claims are not JSON", 0, 'BAD_SIGNATURE');
        }
        if (isset($c['exp']) && is_numeric($c['exp']) && time() >= (int) $c['exp']) {
            throw new GatewayException('the JWT has expired', 0, 'STALE');
        }
        return $c;
    }

    private static function pspKey(string $recordKey): string
    {
        $k = self::unb64u($recordKey);
        if (strlen($k) !== SODIUM_CRYPTO_SIGN_PUBLICKEYBYTES) {
            throw new GatewayException('the PSP record key is 32 bytes in base64url (kid psp-records)', 0, 'BAD_CONFIG');
        }
        return $k;
    }

    private static function b64u(string $b): string
    {
        return rtrim(strtr(base64_encode($b), '+/', '-_'), '=');
    }

    private static function unb64u(string $s): string
    {
        $s = strtr(trim($s), '-_', '+/');
        return (string) base64_decode($s . str_repeat('=', (4 - strlen($s) % 4) % 4), false);
    }

    private function call(string $method, string $path, ?array $body = null): array
    {
        $data = $body === null ? '' : json_encode($body, JSON_UNESCAPED_SLASHES | JSON_UNESCAPED_UNICODE | JSON_THROW_ON_ERROR);
        $ts = time();
        $nonce = self::b64u(random_bytes(18));
        $sig = self::b64u(sodium_crypto_sign_detached(self::signingString($method, $path, $ts, $nonce, $data), $this->secretKey));
        $headers = ['Content-Type: application/json', 'Agent-Id: ' . $this->agentId, 'Agent-Timestamp: ' . $ts, 'Agent-Nonce: ' . $nonce, 'Agent-Signature: ' . $sig];
        [$status, $raw] = $this->transport !== null
            ? ($this->transport)($method, $this->baseUrl . $path, $headers, $data === '' ? null : $data)
            : $this->send($method, $this->baseUrl . $path, $headers, $data === '' ? null : $data);
        $json = $raw === '' ? [] : json_decode($raw, true);
        if (($status < 200 || $status > 299)) {
            $j = is_array($json) ? $json : null;
            throw new GatewayException((string) ($j['error'] ?? 'request failed'), $status, (string) ($j['code'] ?? ''), $j);
        }
        return is_array($json) ? $json : [];
    }

    /** @return array{0:int,1:string} */
    private function send(string $method, string $url, array $headers, ?string $data): array
    {
        $c = curl_init($url);
        curl_setopt_array($c, [CURLOPT_CUSTOMREQUEST => $method, CURLOPT_HTTPHEADER => $headers, CURLOPT_RETURNTRANSFER => true,
            CURLOPT_TIMEOUT_MS => (int) ($this->timeout * 1000), CURLOPT_FOLLOWLOCATION => false]);
        if ($data !== null) {
            curl_setopt($c, CURLOPT_POSTFIELDS, $data);
        }
        $raw = curl_exec($c);
        if ($raw === false) {
            $why = curl_error($c);
            curl_close($c);
            throw new GatewayException('could not reach the PSP: ' . $why, 0, 'NETWORK');
        }
        $status = (int) curl_getinfo($c, CURLINFO_RESPONSE_CODE);
        curl_close($c);
        return [$status, (string) $raw];
    }
}
