export class GatewayError extends Error {
  status: number;
  code: string;
  body: unknown;
}
export function toRupees(amount: string | number): string;

export type OrderStatus = 'CREATED' | 'PROCESSING' | 'PAID' | 'FAILED' | 'EXPIRED' | 'REVERSED' | 'CANCELLED';
export interface Order {
  id: string; orderId: string; status: OrderStatus; message: string;
  amount: string; amountPaise: number; amountRefunded: string;
  checkoutUrl: string; createdAt: string; expiresAt: string;
  paymentIds: string[]; refunds: unknown[] | null; webhooks: unknown[] | null;
  metadata?: Record<string, string>;
}
export interface WebhookEvent {
  event: 'order.paid' | 'order.failed' | 'order.expired' | 'order.reversed' | 'order.cancelled' | 'refund.processed' | 'refund.failed' | 'ping' | string;
  id?: string; orderId?: string; amount?: string; amountPaise?: number; status?: OrderStatus;
  paymentId?: string; deliveryId: string; timestamp: string;
  metadata?: Record<string, string>;
  [k: string]: unknown;
}
export interface ClientOptions {
  baseUrl: string; apiKey: string; webhookSecret?: string; timeoutMs?: number; fetch?: typeof fetch;
}
export class GatewayClient {
  constructor(opts: ClientOptions);
  createOrder(o: { orderId: string; amount: string | number; note?: string; ttlSeconds?: number; returnUrl?: string; metadata?: Record<string, string> }): Promise<Order>;
  getOrder(id: string): Promise<Order>;
  listOrders(q?: { status?: OrderStatus; limit?: number }): Promise<Order[]>;
  cancelOrder(id: string): Promise<Order>;
  refund(id: string, r: { refundId: string; amount?: string | number; reason?: string; pin: string }): Promise<unknown>;
  createLink(l: { linkId: string; amount: string | number; note?: string; ttlSeconds?: number }): Promise<unknown>;
  listLinks(): Promise<unknown[]>;
  cancelLink(id: string): Promise<unknown>;
  listWebhooks(q?: { status?: string }): Promise<unknown[]>;
  resendWebhook(orderId: string, deliveryId: string): Promise<unknown>;
  testWebhook(): Promise<unknown>;
  listKeys(): Promise<{ id: string; source: string; createdAt: string; expiresAt: string; active: boolean }[]>;
  rotateKey(o?: { graceHours?: number }): Promise<unknown>;
  verifyWebhook(rawBody: Buffer | string, headers: Record<string, string | string[] | undefined>, opts?: { toleranceSeconds?: number; now?: () => number }): WebhookEvent;
}
