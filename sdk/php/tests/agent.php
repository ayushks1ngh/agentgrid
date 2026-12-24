<?php
// The agent cases every SDK shares (sdk/conformance/vectors.json, ADR-099). Run: php sdk/php/tests/agent.php
declare(strict_types=1);

require __DIR__ . '/../src/GatewayException.php';
require __DIR__ . '/../src/GatewayClient.php';
require __DIR__ . '/../src/AgentClient.php';

use Agentgrid\AgentClient;
use Agentgrid\GatewayException;

$V = json_decode(file_get_contents(__DIR__ . '/../../conformance/vectors.json'), true, flags: JSON_THROW_ON_ERROR)['agent'];
$failed = 0;
$check = function (bool $ok, string $what) use (&$failed): void {
    if (!$ok) {
        $failed++;
        fwrite(STDERR, "FAIL: $what\n");
    }
};
$throws = function (callable $f): bool {
    try {
        $f();
        return false;
    } catch (GatewayException) {
        return true;
    }
};

$s = $V['signing'];
$check(AgentClient::signingString($s['method'], $s['path'], $s['timestamp'], $s['nonce'], $s['body']) === $s['string'], 'signing string');
$check(AgentClient::publicKeyOf($s['seed']) === $s['publicKey'], 'public key');
$check(AgentClient::signWith($s['seed'], $s['string']) === $s['signature'], 'signature');
$check(AgentClient::verifyReceipt($V['receipt']['ok'], $V['pspRecordKey'])['amount'] === 50, 'receipt');
$check($throws(fn () => AgentClient::verifyReceipt($V['receipt']['tampered'], $V['pspRecordKey'])), 'a tampered receipt is refused');
$check(AgentClient::verifyPspJwt($V['jwt']['ok'], $V['pspRecordKey'])['sub'] === $V['jwt']['sub'], 'jwt');
$check($throws(fn () => AgentClient::verifyPspJwt($V['jwt']['tampered'], $V['pspRecordKey'])), 'a tampered JWT is refused');

// Every request carries a signature the PSP can check.
$pub = AgentClient::publicKeyOf($s['seed']);
$pubRaw = base64_decode(strtr($pub, '-_', '+/') . '=', true);
$good = 0;
$transport = function (string $method, string $url, array $headers, ?string $body) use (&$good, $pubRaw): array {
    $h = [];
    foreach ($headers as $line) {
        [$k, $v] = explode(': ', $line, 2);
        $h[$k] = $v;
    }
    $path = (string) parse_url($url, PHP_URL_PATH);
    $sig = base64_decode(strtr($h['Agent-Signature'], '-_', '+/') . str_repeat('=', (4 - strlen($h['Agent-Signature']) % 4) % 4));
    if ($h['Agent-Id'] === 'agt_1' && sodium_crypto_sign_verify_detached($sig, AgentClient::signingString($method, $path, (int) $h['Agent-Timestamp'], $h['Agent-Nonce'], $body ?? ''), $pubRaw)) {
        $good++;
    }
    return [200, '{"state":"SUCCESS","header":"SIG"}'];
};
$c = new AgentClient('https://psp.example', 'agt_1', $s['seed'], transport: $transport);
$c->pay('shop@bank', '49', 'k1');
$c->reserve();
$check($c->x402Authorize(['x402Version' => 2]) === 'SIG', 'x402 authorize');
$check($good === 3, "signed requests: $good of 3");
$check($throws(fn () => $c->pay('shop@bank', '1', '')), 'a payment without an idempotency key is refused');

if ($failed > 0) {
    fwrite(STDERR, "$failed agent case(s) failed\n");
    exit(1);
}
echo "PHP agent: all cases pass\n";
