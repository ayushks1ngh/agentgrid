import type { KeyObject } from 'node:crypto';
export function signingString(method: string, path: string, timestamp: number | string, nonce: string, body: string): string;
export function agentKey(key: string | KeyObject): KeyObject;
export function publicKeyOf(key: string | KeyObject): string;
export class AgentError extends Error { status: number; body: unknown; }
export interface Payment { txnId: string; state: string; code?: string; amount: number; to: string; agent?: string; }
export interface Approval { id: string; state: 'PENDING' | 'APPROVING' | 'APPROVED' | 'DECLINED'; reason: string; txnId?: string; amount: number; to: string; }
export interface X402Requirement { payTo: string; amount: string; resource: string; nonce: string; }
export interface Paid { type: 'x402-receipt'; txnId: string; agent: string; payTo: string; amount: number; resource: string; nonce: string; paidAt: string; }
export class AgentClient {
  constructor(opts: { baseUrl: string; agentId: string; key: string | KeyObject; fetch?: typeof fetch });
  pay(p: { to: string; amount: string | number; note?: string; idempotencyKey: string }): Promise<Payment | { state: 'NEEDS_APPROVAL'; approval: Approval }>;
  payOrder(orderId: string): Promise<unknown>;
  reserve(): Promise<{ remaining: number; spent: number; perPayment: number; expires: number; payees: string[]; status: string }>;
  approval(id: string): Promise<Approval>;
  makeToken(t: { payee: string; amount: string | number; minutes?: number }): Promise<{ token: string; payee: string; amount: number; expiresAt: string }>;
  payApiCall(r: X402Requirement): Promise<string>;
  fetchPaying(url: string, init?: RequestInit): Promise<Response>;
  /** x402 v2: the PAYMENT-SIGNATURE header value for a decoded PAYMENT-REQUIRED. */
  x402Authorize(paymentRequired: Record<string, unknown>): Promise<string>;
  /** AP2: pay a CartMandate; returns the PaymentMandate and the order. */
  payCartMandate(cartMandate: Record<string, unknown>, paymentMandateId?: string): Promise<{ payment_mandate: Record<string, unknown>; order: Record<string, unknown> }>;
  /** AP2: the reserve as an IntentMandate, with the PSP's attestation (a JWT). */
  intentMandate(): Promise<{ intent_mandate: Record<string, unknown>; attestation: string }>;
}
export function verifyPspJwt(token: string, pspRecordKey: string, now?: number): Record<string, unknown>;
export function verifyReceipt(receipt: string | { record: string; signature: string }, pspRecordKey: string): Paid;
export function pspRecordKey(pspBaseUrl: string, f?: typeof fetch): Promise<string>;
export function requirePayment(o: { payTo: string; amount: string | ((req: any) => string); recordKey: string; resourceOf?: (req: any) => string; nonceTtlMs?: number }): (req: any, res: any, next: () => void) => void;
