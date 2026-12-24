<?php

declare(strict_types=1);

namespace Agentgrid;

/** A failed call, or a webhook that did not check out. */
final class GatewayException extends \RuntimeException
{
    /**
     * @param int $status HTTP status, 0 when the request never got an answer
     * @param string $errorCode the gateway's code, or one of ours (BAD_AMOUNT, BAD_SIGNATURE, STALE, BAD_CONFIG, NETWORK)
     * @param array<string, mixed>|null $body the gateway's answer, when there was one
     */
    public function __construct(string $message, public readonly int $status = 0, public readonly string $errorCode = '', public readonly ?array $body = null)
    {
        parent::__construct($message);
    }
}
