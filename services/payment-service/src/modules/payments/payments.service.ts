import {
  Injectable,
  NotFoundException,
  ServiceUnavailableException,
  InternalServerErrorException,
  Inject,
  ConflictException,
  BadRequestException,
} from '@nestjs/common';
import { ConfigService } from '@nestjs/config';
import { InjectPinoLogger, PinoLogger } from 'nestjs-pino';
import Stripe from 'stripe';
import { and, eq, inArray } from 'drizzle-orm';
import { createHash } from 'crypto';
import { RegisterSavedPaymentMethodDto } from './payments.dto';
import { PAYMENT_VAULT_PROVIDER, type PaymentVaultProvider } from './payment-vault.provider';
import { sameAttempt, matchesIntent, PaymentsRepository } from './payments.repository';
import { OrderServiceClient } from './order-service.client';
import { AttendanceServiceClient } from './attendance-service.client';
import { STRIPE_CLIENT } from './stripe.constants';
import { buildOutboxRow } from './outbox-row';
import { safeErrorFields } from '../../common/logging/safe-error';
import { expiresAtSchema } from '../../kafka/order-events';
import {
  type Payment,
  type SavedPaymentMethod,
  PAYMENT_STATUS,
  REFUND_STATUS,
  outbox,
  payments,
  refunds,
} from '../../database/schema';
import { DRIZZLE_DB, type DrizzleDB } from '../../database/database.module';

interface RegisterSavedPaymentMethodContext {
  source: string;
  userAgent?: string;
  ipAddress?: string;
}

export interface ChargePaymentDto {
  orderId: string;
  userId: string;
  /** Stripe token or paymentMethodId from the client. */
  token?: string;
  savedPaymentMethodId?: string;
  /** X-User-Id-Sig from Kong (validates the user ID). */
  userIdSig?: string;
}

export interface RequestRefundDto {
  orderId: string;
  reason: string;
  userId: string;
  userIdSig?: string;
}

export interface RequestRefundResult {
  payment: Payment;
  refundId: string;
  status: 'REQUESTED' | 'PROCESSING' | 'COMPLETED' | 'FAILED';
}

const PAYABLE_ORDER_STATUSES = new Set(['created', 'awaiting_payment']);
const TERMINAL_PAYMENT_STATUSES = new Set<string>([
  PAYMENT_STATUS.COMPLETED,
  PAYMENT_STATUS.REFUNDED,
]);
// Stripe may prune create keys after 24 hours. Allow margin for network retries.
const CREATE_RETRY_WINDOW_MS = 23 * 60 * 60 * 1000;
// stripe-node 17.7 defaults: 3 x 80s plus 2 x 60s maximum Retry-After,
// plus 60s margin. A socket timeout cannot bound provider-side execution.
const ATTEMPT_WINDOW_MS = 7 * 60 * 1000;
const DEFINITE_CARD_ERRORS = new Set([
  'card_declined',
  'expired_card',
  'incorrect_cvc',
  'incorrect_number',
  'invalid_cvc',
  'invalid_number',
  'invalid_expiry_month',
  'invalid_expiry_year',
]);
const FAILED_INTENT_STATUSES = new Set<Stripe.PaymentIntent.Status>([
  'canceled',
  'requires_payment_method',
]);
const MOCK_DECLINED_TOKEN = 'pm_mock_declined';
const MOCK_DECLINED_REASON = 'Mock payment declined';
const REFUND_REASON_MAX_LENGTH = 500;
const REFUND_WINDOW_HOURS = 24;

@Injectable()
export class PaymentsService {
  constructor(
    @InjectPinoLogger(PaymentsService.name)
    private readonly logger: PinoLogger,
    private readonly paymentsRepo: PaymentsRepository,
    private readonly orderServiceClient: OrderServiceClient,
    @Inject(STRIPE_CLIENT) private readonly stripe: Stripe,
    @Inject(PAYMENT_VAULT_PROVIDER)
    private readonly paymentVaultProvider: PaymentVaultProvider,
    private readonly config: ConfigService,
    @Inject(DRIZZLE_DB) private readonly db: DrizzleDB,
  ) {}

  // Injected as a property: only buyer refund requests use it. A missing provider
  // still fails at startup.
  @Inject(AttendanceServiceClient)
  private readonly attendanceServiceClient!: AttendanceServiceClient;

  /**
   * Returns true when STRIPE_SECRET_KEY contains 'test_mock'.
   *
   * Handles both 'test_mock' (bare) and 'sk_test_mock' (with prefix) — fixes
   * a bug where the bare equality check missed the sk_ prefix variant
   * present in local dev docker-compose.
   */
  private get isMockMode(): boolean {
    return this.config.get<string>('STRIPE_SECRET_KEY')?.includes('test_mock') ?? false;
  }

  private auditInfo(event: string, context: Record<string, unknown>): void {
    this.logger.info({ event, ...context }, 'Payment audit event');
  }

  private auditWarn(event: string, context: Record<string, unknown>): void {
    this.logger.warn({ event, ...context }, 'Payment audit event');
  }

  private auditError(event: string, context: Record<string, unknown>): void {
    this.logger.error({ event, ...context }, 'Payment audit event');
  }

  private errorAuditDetails(err: unknown): Record<string, unknown> {
    if (err instanceof Stripe.errors.StripeError) {
      return {
        errorName: err.name,
        errorType: err.type,
        errorCode: err.code,
      };
    }

    if (err instanceof Error) {
      return {
        errorName: err.name,
        errorMessage: err.message,
      };
    }

    return { errorMessage: String(err) };
  }

  private isMockDeclinedToken(token: string): boolean {
    return token === MOCK_DECLINED_TOKEN;
  }

  private normalizeConsentSource(source: string): string {
    const trimmed = source.trim();
    return trimmed.length > 0 ? trimmed.slice(0, 64) : 'unknown';
  }

  private hashIpAddress(ipAddress?: string): string | null {
    if (!ipAddress) {
      return null;
    }

    const trimmed = ipAddress.trim();
    if (!trimmed) {
      return null;
    }

    return createHash('sha256').update(trimmed).digest('hex');
  }

  private isDefaultConflictError(error: unknown): boolean {
    if (!error || typeof error !== 'object') {
      return false;
    }

    const candidate = error as { code?: string; constraint?: string };
    return (
      candidate.code === '23505' &&
      candidate.constraint === 'uniq_saved_payment_methods_single_default'
    );
  }

  private async setDefaultWithConflictHandling(
    userId: string,
    id: string,
  ): Promise<SavedPaymentMethod | null> {
    try {
      return await this.paymentsRepo.setDefaultSavedPaymentMethod(userId, id);
    } catch (error) {
      if (this.isDefaultConflictError(error)) {
        throw new ConflictException({
          error: {
            code: 'DEFAULT_PAYMENT_METHOD_CONFLICT',
            message: 'Another default payment method update was processed concurrently. Retry.',
          },
        });
      }

      throw error;
    }
  }

  private buildMockStripeIntentId(
    orderId: string,
    outcome: 'succeeded' | 'failed' = 'succeeded',
  ): string {
    return outcome === 'failed' ? `mock_pi_failed_${orderId}` : `mock_pi_${orderId}`;
  }

  private async resolveMockChargeOutcome(
    order: {
      orderId: string;
      userId: string;
      amount: number;
      currency: string;
    },
    token: string,
  ): Promise<Payment> {
    if (this.isMockDeclinedToken(token)) {
      return this.failMockCharge(
        order.orderId,
        order.userId,
        order.amount,
        order.currency,
        MOCK_DECLINED_REASON,
      );
    }

    return this.completeMockPayment(order.orderId, order.userId, order.amount, order.currency);
  }

  private async resolveChargeToken(dto: ChargePaymentDto): Promise<string> {
    if (dto.token) {
      return dto.token;
    }

    if (!dto.savedPaymentMethodId) {
      throw new BadRequestException({
        error: {
          code: 'MISSING_PAYMENT_SOURCE',
          message: 'Either token or savedPaymentMethodId is required',
        },
      });
    }

    const savedPaymentMethod = await this.paymentsRepo.findSavedPaymentMethodById(
      dto.savedPaymentMethodId,
    );
    if (
      !savedPaymentMethod ||
      savedPaymentMethod.userId !== dto.userId ||
      savedPaymentMethod.deletedAt
    ) {
      throw new NotFoundException({
        error: {
          code: 'PAYMENT_METHOD_NOT_FOUND',
          message: 'Saved payment method not found',
        },
      });
    }

    return savedPaymentMethod.providerPaymentMethodId;
  }

  /**
   * Create a new payment for an order.
   * Idempotent: if a payment for the given orderId already exists, returns it.
   */
  async charge(dto: ChargePaymentDto): Promise<Payment> {
    this.auditInfo('payment.charge.attempted', {
      orderId: dto.orderId,
      userId: dto.userId,
    });

    // Idempotency check — Kafka may redeliver the same event
    const existing = await this.paymentsRepo.findByOrderId(dto.orderId);
    if (existing) {
      if (existing.userId !== dto.userId) {
        this.auditWarn('payment.charge.rejected', {
          orderId: dto.orderId,
          paymentId: existing.id,
          userId: dto.userId,
          reason: 'user_mismatch',
        });
        throw new NotFoundException({
          error: { code: 'ORDER_NOT_FOUND', message: 'Order not found' },
        });
      }

      if (existing.status === PAYMENT_STATUS.PENDING) {
        // The order can have closed since the last attempt. If it cannot be read
        // this throws: nothing goes to Stripe and the payment stays pending.
        const current = await this.orderServiceClient.getOrderSnapshot(
          dto.orderId,
          dto.userId,
          dto.userIdSig,
        );
        if (!PAYABLE_ORDER_STATUSES.has(current.status)) {
          return this.settleClosedOrderPayment(existing, current.status);
        }

        const token = await this.resolveChargeToken(dto);
        this.auditInfo('payment.charge.resumed', {
          orderId: dto.orderId,
          paymentId: existing.id,
          stripeIntentId: existing.stripePaymentIntentId,
        });
        this.logger.info(
          { orderId: dto.orderId, paymentId: existing.id },
          'Pending payment already exists — attempting to continue charge',
        );
        return this.confirmPendingPayment(existing, token);
      }

      if (
        existing.status === PAYMENT_STATUS.FAILED &&
        existing.stripePaymentIntentId &&
        !this.isMockMode
      ) {
        const intent = await this.readIntent(existing.stripePaymentIntentId);
        if (intent?.status === 'succeeded') {
          return this.resolveStripeIntentOutcome(existing, intent);
        }
        return (await this.paymentsRepo.findById(existing.id)) ?? existing;
      }

      this.auditInfo('payment.charge.returned_existing', {
        orderId: dto.orderId,
        paymentId: existing.id,
        status: existing.status,
      });

      this.logger.info(
        { orderId: dto.orderId, paymentId: existing.id },
        'Payment already exists — skipping duplicate',
      );
      return existing;
    }

    const order = await this.orderServiceClient.getOrderSnapshot(
      dto.orderId,
      dto.userId,
      dto.userIdSig,
    );
    if (!PAYABLE_ORDER_STATUSES.has(order.status)) {
      throw this.orderNotPayable({
        orderId: order.orderId,
        userId: order.userId,
        orderStatus: order.status,
      });
    }

    const token = await this.resolveChargeToken(dto);

    if (this.isMockMode) {
      // Mock path: deterministically complete or fail based on the supplied test token.
      return this.resolveMockChargeOutcome(order, token);
    }

    // Real Stripe path: create PENDING first, then attempt charge
    const payment = await this.paymentsRepo.create({
      orderId: order.orderId,
      userId: order.userId,
      amount: order.amount,
      currency: order.currency,
      status: PAYMENT_STATUS.PENDING,
    });

    this.logger.info(
      { paymentId: payment.id, orderId: order.orderId },
      'Payment created (pending)',
    );
    this.auditInfo('payment.charge.record_created', {
      orderId: order.orderId,
      paymentId: payment.id,
      userId: order.userId,
      amount: order.amount,
      currency: order.currency,
      status: payment.status,
    });

    // Publish payment.initiated event to notify order-service to transition to AWAITING_PAYMENT
    await this.db.transaction(async (tx) => {
      await tx.insert(outbox).values(
        buildOutboxRow('payments.payment.initiated', order.orderId, {
          orderId: order.orderId,
          paymentId: payment.id,
          userId: order.userId,
          amount: order.amount,
          currency: order.currency,
        }),
      );
    });

    return this.confirmPendingPayment(payment, token);
  }

  async requestRefund(dto: RequestRefundDto): Promise<RequestRefundResult> {
    const reason = dto.reason.trim();
    if (!reason) {
      throw new BadRequestException({
        error: {
          code: 'REFUND_REASON_REQUIRED',
          message: 'Refund reason is required',
        },
      });
    }
    if (reason.length > REFUND_REASON_MAX_LENGTH) {
      throw new BadRequestException({
        error: {
          code: 'REFUND_REASON_TOO_LONG',
          message: `Refund reason must be at most ${REFUND_REASON_MAX_LENGTH} characters`,
        },
      });
    }

    const order = await this.orderServiceClient.getOrderSnapshot(
      dto.orderId,
      dto.userId,
      dto.userIdSig,
    );
    if (order.status !== 'complete') {
      throw new ConflictException({
        error: {
          code: 'ORDER_NOT_REFUNDABLE',
          message: 'Order is not refundable in its current state',
        },
      });
    }
    if (!order.startsAt) {
      throw new ConflictException({
        error: {
          code: 'ORDER_NOT_REFUNDABLE',
          message: 'Order refund window has closed',
        },
      });
    }

    // Elapsed hours, as order-service counts them: calendar arithmetic in local
    // time is an hour off across a daylight saving change.
    const cutoffAt = Date.parse(order.startsAt) - REFUND_WINDOW_HOURS * 60 * 60 * 1000;
    if (!(Date.now() < cutoffAt)) {
      throw new ConflictException({
        error: {
          code: 'ORDER_NOT_REFUNDABLE',
          message: 'Order refund window has closed',
        },
      });
    }

    const payment = await this.paymentsRepo.findByOrderId(dto.orderId);
    if (!payment || payment.userId !== dto.userId) {
      throw new NotFoundException({
        error: { code: 'PAYMENT_NOT_FOUND', message: 'Payment not found' },
      });
    }
    if (payment.status === PAYMENT_STATUS.REFUNDED) {
      throw new ConflictException({
        error: {
          code: 'REFUND_ALREADY_EXISTS',
          message: 'Refund already requested for this order',
        },
      });
    }
    if (payment.status !== PAYMENT_STATUS.COMPLETED) {
      throw new ConflictException({
        error: {
          code: 'REFUND_NOT_ALLOWED',
          message: 'Payment is not refundable in its current state',
        },
      });
    }

    const alreadyRequested = () =>
      new ConflictException({
        error: {
          code: 'REFUND_ALREADY_EXISTS',
          message: 'Refund already requested for this order',
        },
      });
    // A refund under way is reported as that, whether or not attendance-service answers.
    if (await this.hasLiveRefund(payment.orderId)) {
      throw alreadyRequested();
    }
    // Buyer requests only: refunds the system makes go straight to enqueueRefund.
    if (await this.attendanceServiceClient.hasUsedPass(dto.orderId, dto.userId, dto.userIdSig)) {
      throw new ConflictException({
        error: {
          code: 'REFUND_PASS_USED',
          message: 'A pass from this order has been used to enter, so it cannot be refunded.',
        },
      });
    }

    // The payment stays COMPLETED until the refund executor gets confirmation
    // from the refund provider; only then does it become REFUNDED.
    const refund = await this.enqueueRefund(payment, reason);
    if (!refund) {
      throw alreadyRequested();
    }

    this.auditInfo('payment.refund.requested', {
      orderId: payment.orderId,
      paymentId: payment.id,
      refundId: refund.id,
      userId: payment.userId,
      amount: payment.amount,
    });

    return {
      payment,
      refundId: refund.id,
      status: 'REQUESTED',
    };
  }

  /** The statuses the one-live-refund-per-order index covers. */
  private async hasLiveRefund(orderId: string): Promise<boolean> {
    const rows = await this.db
      .select({ id: refunds.id })
      .from(refunds)
      .where(
        and(
          eq(refunds.orderId, orderId),
          inArray(refunds.status, [
            REFUND_STATUS.REQUESTED,
            REFUND_STATUS.PROCESSING,
            REFUND_STATUS.COMPLETED,
          ]),
        ),
      )
      .limit(1);
    return rows.length > 0;
  }

  /**
   * Queues a refund for the executor and records `payments.refund.requested`,
   * in one transaction. Returns null when the order already has a live refund:
   * the unique index on live refunds per order makes this safe under
   * concurrent requests and redelivered events.
   */
  async enqueueRefund(
    payment: Pick<Payment, 'id' | 'orderId' | 'userId' | 'amount'>,
    reason: string,
  ): Promise<{ id: string } | null> {
    return this.db.transaction(async (tx) => {
      const [refund] = await tx
        .insert(refunds)
        .values({
          paymentId: payment.id,
          orderId: payment.orderId,
          amount: payment.amount,
          reason,
          status: REFUND_STATUS.REQUESTED,
        })
        .onConflictDoNothing()
        .returning({ id: refunds.id });
      if (!refund) return null;

      await tx.insert(outbox).values(
        buildOutboxRow('payments.refund.requested', payment.orderId, {
          orderId: payment.orderId,
          paymentId: payment.id,
          refundId: refund.id,
          userId: payment.userId,
          amount: payment.amount,
          reason,
        }),
      );
      return refund;
    });
  }

  /**
   * Refunds a payment that order-service captured for an order it could not
   * fulfil (the order had already been cancelled, or its seats were released).
   *
   * Redelivery is safe: enqueueRefund allows one live refund per order. A
   * missing payment throws so the event is retried and then dead-lettered —
   * the buyer may have been charged, so it must not be dropped silently.
   */
  async processOrderUnfulfillableEvent(event: { orderId: string; reason: string }): Promise<void> {
    const payment = await this.paymentsRepo.findByOrderId(event.orderId);
    if (!payment) {
      throw new Error(`No payment found for unfulfillable order ${event.orderId}`);
    }

    if (payment.status !== PAYMENT_STATUS.COMPLETED) {
      // Nothing was taken (or it has already been given back), so nothing to refund.
      this.auditInfo('payment.unfulfillable.ignored', {
        orderId: event.orderId,
        paymentId: payment.id,
        paymentStatus: payment.status,
        reason: event.reason,
      });
      return;
    }

    const refund = await this.enqueueRefund(
      payment,
      `Order could not be fulfilled (${event.reason})`,
    );
    this.auditInfo(
      refund ? 'payment.unfulfillable.refund_queued' : 'payment.unfulfillable.refund_exists',
      {
        orderId: event.orderId,
        paymentId: payment.id,
        refundId: refund?.id,
        reason: event.reason,
      },
    );
  }

  async registerSavedPaymentMethod(
    userId: string,
    dto: RegisterSavedPaymentMethodDto,
    context: RegisterSavedPaymentMethodContext,
  ): Promise<SavedPaymentMethod> {
    if (!dto.consentAccepted) {
      throw new BadRequestException({
        error: {
          code: 'CONSENT_REQUIRED',
          message: 'Explicit card-on-file consent is required',
        },
      });
    }

    const consentVersion = dto.consentVersion.trim();
    if (!consentVersion) {
      throw new BadRequestException({
        error: {
          code: 'CONSENT_REQUIRED',
          message: 'Consent version is required',
        },
      });
    }

    this.auditInfo('payment.method.register.attempted', {
      userId,
      providerPaymentMethodId: dto.providerPaymentMethodId,
      consentVersion,
      consentSource: this.normalizeConsentSource(context.source),
    });

    const existingByProvider = await this.paymentsRepo.findSavedPaymentMethodByProviderId(
      dto.providerPaymentMethodId,
    );
    if (existingByProvider && existingByProvider.deletedAt) {
      throw new ConflictException({
        error: {
          code: 'PAYMENT_METHOD_EXISTS',
          message: 'Saved payment method already exists',
        },
      });
    }

    if (existingByProvider && existingByProvider.userId !== userId) {
      throw new ConflictException({
        error: {
          code: 'PAYMENT_METHOD_EXISTS',
          message: 'Saved payment method already exists',
        },
      });
    }

    if (existingByProvider) {
      if (dto.setAsDefault) {
        const updated = await this.setDefaultWithConflictHandling(userId, existingByProvider.id);
        if (updated) {
          return updated;
        }
      }
      return existingByProvider;
    }

    let paymentCustomer = await this.paymentsRepo.findPaymentCustomerByUserId(userId);
    if (!paymentCustomer) {
      const customer = await this.paymentVaultProvider.ensureCustomer(userId);
      paymentCustomer = await this.paymentsRepo.createPaymentCustomer({
        userId,
        provider: customer.provider,
        providerCustomerId: customer.providerCustomerId,
      });
    }

    const attached = await this.paymentVaultProvider.attachPaymentMethod({
      providerCustomerId: paymentCustomer.providerCustomerId,
      providerPaymentMethodId: dto.providerPaymentMethodId,
    });

    const savedPaymentMethod = await this.paymentsRepo.createSavedPaymentMethod({
      userId,
      paymentCustomerId: paymentCustomer.id,
      provider: paymentCustomer.provider,
      providerPaymentMethodId: attached.providerPaymentMethodId,
      brand: attached.brand,
      last4: attached.last4,
      expMonth: attached.expMonth,
      expYear: attached.expYear,
      fingerprint: attached.fingerprint ?? null,
      isDefault: false,
      consentGivenAt: new Date(),
      consentVersion,
      consentSource: this.normalizeConsentSource(context.source),
      consentIpHash: this.hashIpAddress(context.ipAddress),
      consentUserAgent: context.userAgent?.slice(0, 512) ?? null,
    });

    if (dto.setAsDefault) {
      const updated = await this.setDefaultWithConflictHandling(userId, savedPaymentMethod.id);
      if (updated) {
        return updated;
      }
    }

    this.auditInfo('payment.method.register.completed', {
      userId,
      savedPaymentMethodId: savedPaymentMethod.id,
    });

    return savedPaymentMethod;
  }

  async listSavedPaymentMethods(userId: string): Promise<SavedPaymentMethod[]> {
    return this.paymentsRepo.listSavedPaymentMethodsByUserId(userId);
  }

  async setDefaultSavedPaymentMethod(userId: string, id: string): Promise<SavedPaymentMethod> {
    const savedPaymentMethod = await this.paymentsRepo.findSavedPaymentMethodById(id);
    if (
      !savedPaymentMethod ||
      savedPaymentMethod.userId !== userId ||
      savedPaymentMethod.deletedAt
    ) {
      throw new NotFoundException({
        error: {
          code: 'PAYMENT_METHOD_NOT_FOUND',
          message: 'Saved payment method not found',
        },
      });
    }

    const updated = await this.setDefaultWithConflictHandling(userId, id);
    if (!updated) {
      throw new NotFoundException({
        error: {
          code: 'PAYMENT_METHOD_NOT_FOUND',
          message: 'Saved payment method not found',
        },
      });
    }

    this.auditInfo('payment.method.default.updated', {
      userId,
      savedPaymentMethodId: id,
    });

    return updated;
  }

  async deleteSavedPaymentMethod(userId: string, id: string): Promise<void> {
    const savedPaymentMethod = await this.paymentsRepo.findSavedPaymentMethodById(id);
    if (
      !savedPaymentMethod ||
      savedPaymentMethod.userId !== userId ||
      savedPaymentMethod.deletedAt
    ) {
      throw new NotFoundException({
        error: {
          code: 'PAYMENT_METHOD_NOT_FOUND',
          message: 'Saved payment method not found',
        },
      });
    }

    await this.paymentVaultProvider.detachPaymentMethod(savedPaymentMethod.providerPaymentMethodId);
    await this.paymentsRepo.softDeleteSavedPaymentMethod(userId, id);

    this.auditInfo('payment.method.deleted', {
      userId,
      savedPaymentMethodId: id,
    });
  }

  async findById(id: string): Promise<Payment> {
    const payment = await this.paymentsRepo.findById(id);
    if (!payment) {
      throw new NotFoundException({
        error: { code: 'PAYMENT_NOT_FOUND', message: 'Payment not found' },
      });
    }
    return payment;
  }

  async findByOrderId(orderId: string): Promise<Payment> {
    const payment = await this.paymentsRepo.findByOrderId(orderId);
    if (!payment) {
      throw new NotFoundException({
        error: { code: 'PAYMENT_NOT_FOUND', message: 'Payment not found' },
      });
    }
    return payment;
  }

  /**
   * Process an order event received from Kafka.
   *
   * In mock mode: immediately marks the payment as COMPLETED and writes the
   * payments.payment.captured event to the outbox in a single DB transaction.
   *
   * In real mode: records the order-created signal for observability only.
   * Payment creation and Stripe initiation happen exclusively via POST /api/payments.
   */
  async processOrderCreatedEvent(event: {
    orderId: string;
    userId: string;
    amount?: number;
    currency?: string;
    expiresAt?: string;
  }): Promise<void> {
    this.logger.info(
      { orderId: event.orderId, mock: this.isMockMode },
      'Processing order.created event',
    );

    try {
      // Idempotency: if we already processed this order, skip silently
      const existing = await this.paymentsRepo.findByOrderId(event.orderId);
      if (existing) {
        this.auditInfo('payment.order_created.ignored', {
          orderId: event.orderId,
          paymentId: existing.id,
          mode: this.isMockMode ? 'mock' : 'real',
          reason: 'payment_exists',
          status: existing.status,
        });
        this.logger.info({ orderId: event.orderId }, 'Order already processed — skipping');
        return;
      }

      if (!this.isMockMode) {
        this.auditInfo('payment.order_created.ignored', {
          orderId: event.orderId,
          userId: event.userId,
          mode: 'real',
          reason: 'awaiting_explicit_charge',
        });
        this.logger.info(
          { orderId: event.orderId },
          'Observed order.created in real mode — awaiting explicit payment initiation',
        );
        return;
      }

      // Without an amount there is nothing to charge. This is what order-service
      // sends, and the buyer has not paid yet.
      if (event.amount === undefined) {
        this.auditInfo('payment.order_created.ignored', {
          orderId: event.orderId,
          userId: event.userId,
          mode: 'mock',
          reason: 'awaiting_explicit_charge',
        });
        return;
      }

      // A replayed or late event can name an order that has since expired or
      // been cancelled. Once the payment window is over, nothing may be charged.
      // An expiry that cannot be read is treated as passed.
      if (
        event.expiresAt !== undefined &&
        !(
          expiresAtSchema.safeParse(event.expiresAt).success &&
          Date.parse(event.expiresAt) > Date.now()
        )
      ) {
        this.auditInfo('payment.order_created.ignored', {
          orderId: event.orderId,
          mode: 'mock',
          reason: 'order_expired',
        });
        return;
      }

      this.auditInfo('payment.order_created.mock_autocomplete', {
        orderId: event.orderId,
        userId: event.userId,
        amount: event.amount,
        currency: event.currency ?? 'usd',
      });

      // Mock path: create payment as COMPLETED and write outbox entry atomically.
      // This allows the full order flow to complete in local dev and test environments.
      await this.completeMockPayment(
        event.orderId,
        event.userId,
        event.amount,
        event.currency ?? 'usd',
      );
    } catch (err) {
      this.auditError('payment.order_created.failed', {
        orderId: event.orderId,
        mode: this.isMockMode ? 'mock' : 'real',
        ...safeErrorFields(err),
      });
      this.logger.error(
        { orderId: event.orderId, ...safeErrorFields(err) },
        'Failed to process order event',
      );
      // Re-throw so the Kafka consumer can route to DLQ
      throw err;
    }
  }

  /**
   * Verify a Stripe webhook payload and return the parsed event.
   * Throws if the signature is invalid or STRIPE_WEBHOOK_SECRET is not configured.
   */
  constructWebhookEvent(payload: Buffer | string, sig: string): Stripe.Event {
    const secret = this.config.get<string>('STRIPE_WEBHOOK_SECRET');
    if (!secret) {
      throw new Error('STRIPE_WEBHOOK_SECRET is not configured');
    }
    return this.stripe.webhooks.constructEvent(payload, sig, secret);
  }

  /**
   * Route a verified Stripe event to the appropriate handler.
   * Unknown event types are logged and ignored (Stripe sends many event types).
   */
  async handleStripeEvent(event: Stripe.Event): Promise<void> {
    const stripeObject = event.data.object as Stripe.PaymentIntent | undefined;
    this.auditInfo('payment.webhook.received', {
      webhookType: event.type,
      paymentId: stripeObject?.metadata?.paymentId,
      stripeIntentId: stripeObject?.id,
    });
    this.logger.info({ type: event.type }, 'Stripe webhook received');
    switch (event.type) {
      case 'payment_intent.succeeded': {
        const pi = event.data.object;
        const paymentId = pi.metadata?.paymentId;
        if (paymentId) {
          await this.completeStripePayment(paymentId, pi.id);
        } else {
          this.auditWarn('payment.webhook.ignored', {
            webhookType: event.type,
            stripeIntentId: pi.id,
            reason: 'missing_payment_id',
          });
          this.logger.warn(
            { intentId: pi.id },
            'payment_intent.succeeded: missing paymentId in metadata',
          );
        }
        break;
      }
      case 'payment_intent.canceled':
      case 'payment_intent.payment_failed': {
        const pf = event.data.object;
        const paymentId = pf.metadata?.paymentId;
        const reason = pf.last_payment_error?.message ?? 'Payment failed';
        if (paymentId) {
          await this.failStripePayment(paymentId, reason, pf.id);
        } else {
          this.auditWarn('payment.webhook.ignored', {
            webhookType: event.type,
            stripeIntentId: pf.id,
            reason: 'missing_payment_id',
          });
          this.logger.warn(
            { intentId: pf.id },
            'payment_intent.payment_failed: missing paymentId in metadata',
          );
        }
        break;
      }
      default:
        this.auditInfo('payment.webhook.ignored', {
          webhookType: event.type,
          reason: 'unhandled_type',
        });
        this.logger.info({ type: event.type }, 'Stripe event ignored (not handled)');
    }
  }

  /**
   * Mark a payment FAILED and write a payments.payment.failed outbox event.
   * This causes order-service to cancel the order and release any seat holds.
   */
  async failStripePayment(
    paymentId: string,
    reason: string,
    stripeIntentId?: string,
  ): Promise<void> {
    const payment = await this.paymentsRepo.findById(paymentId);
    if (!payment) {
      this.auditWarn('payment.webhook.transition_ignored', {
        transition: 'failed',
        paymentId,
        stripeIntentId,
        reason: 'payment_not_found',
      });
      this.logger.warn({ paymentId }, 'failStripePayment: payment not found — skipping');
      return;
    }

    if (TERMINAL_PAYMENT_STATUSES.has(payment.status)) {
      this.auditInfo('payment.webhook.transition_ignored', {
        transition: 'failed',
        orderId: payment.orderId,
        paymentId,
        stripeIntentId,
        reason: 'already_terminal',
        currentStatus: payment.status,
      });
      this.logger.info(
        { paymentId, currentStatus: payment.status },
        'failStripePayment: payment already terminal — skipping duplicate transition',
      );
      return;
    }

    if (this.hasMismatchedStripeIntentId(payment, stripeIntentId)) {
      this.auditWarn('payment.webhook.transition_ignored', {
        transition: 'failed',
        orderId: payment.orderId,
        paymentId,
        stripeIntentId,
        expectedStripeIntentId: payment.stripePaymentIntentId,
        reason: 'stripe_intent_mismatch',
      });
      this.logger.warn(
        {
          paymentId,
          expectedStripeIntentId: payment.stripePaymentIntentId,
          receivedStripeIntentId: stripeIntentId,
        },
        'failStripePayment: Stripe intent ID mismatch — skipping transition',
      );
      return;
    }

    if (!stripeIntentId) return;
    // A failure snapshot may predate another confirmation on this intent.
    // Ask Stripe to redeliver without extending the window on every retry.
    if (
      payment.status === PAYMENT_STATUS.PENDING &&
      Date.now() - payment.updatedAt.getTime() < ATTEMPT_WINDOW_MS
    ) {
      throw new ServiceUnavailableException('Payment attempt in progress');
    }
    const intent = await this.readIntent(stripeIntentId);
    if (!intent) throw new ServiceUnavailableException('Cannot verify Stripe intent');
    if (intent.status === 'succeeded') return this.completeStripePayment(paymentId, stripeIntentId);
    if (payment.status !== PAYMENT_STATUS.PENDING) return;
    if (!FAILED_INTENT_STATUSES.has(intent.status)) {
      await this.paymentsRepo.updateStatus(
        paymentId,
        PAYMENT_STATUS.PENDING,
        stripeIntentId,
        payment.updatedAt,
      );
      return;
    }

    let transitionApplied = false;

    await this.db.transaction(async (tx) => {
      const [updatedPayment] = await tx
        .update(payments)
        .set({
          status: PAYMENT_STATUS.FAILED,
          stripePaymentIntentId: stripeIntentId,
          updatedAt: new Date(),
        })
        .where(
          and(
            eq(payments.id, paymentId),
            eq(payments.status, PAYMENT_STATUS.PENDING),
            matchesIntent(stripeIntentId),
            sameAttempt(payment.updatedAt),
          ),
        )
        .returning();

      if (!updatedPayment) {
        return;
      }

      transitionApplied = true;

      await tx.insert(outbox).values(
        buildOutboxRow('payments.payment.failed', payment.orderId, {
          orderId: payment.orderId,
          paymentId,
          userId: payment.userId,
          reason,
        }),
      );
    });

    if (!transitionApplied) {
      const currentPayment = await this.paymentsRepo.findById(paymentId);
      if (
        currentPayment?.status === PAYMENT_STATUS.PENDING &&
        !this.hasMismatchedStripeIntentId(currentPayment, stripeIntentId)
      ) {
        throw new ServiceUnavailableException('Payment attempt changed');
      }

      this.auditInfo('payment.webhook.transition_ignored', {
        transition: 'failed',
        orderId: payment.orderId,
        paymentId,
        stripeIntentId,
        reason: 'state_changed_concurrently',
        currentStatus: currentPayment?.status,
      });
      this.logger.info(
        { paymentId, currentStatus: currentPayment?.status },
        'failStripePayment: payment state changed concurrently — skipping duplicate transition',
      );
      return;
    }

    this.auditWarn('payment.webhook.transition_applied', {
      transition: 'failed',
      orderId: payment.orderId,
      paymentId,
      stripeIntentId,
    });

    this.logger.warn({ paymentId, reason }, 'Payment marked FAILED — outbox entry written');
  }

  /**
   * Complete a real Stripe payment and publish the outbox event atomically.
   * Called from the Stripe webhook handler once a PaymentIntent is confirmed.
   */
  async completeStripePayment(paymentId: string, stripeIntentId: string): Promise<void> {
    const payment = await this.paymentsRepo.findById(paymentId);
    if (!payment) {
      this.auditWarn('payment.webhook.transition_ignored', {
        transition: 'completed',
        paymentId,
        stripeIntentId,
        reason: 'payment_not_found',
      });
      this.logger.warn({ paymentId }, 'completeStripePayment: payment not found — skipping');
      return;
    }

    if (TERMINAL_PAYMENT_STATUSES.has(payment.status)) {
      this.auditInfo('payment.webhook.transition_ignored', {
        transition: 'completed',
        orderId: payment.orderId,
        paymentId,
        stripeIntentId,
        reason: 'already_terminal',
        currentStatus: payment.status,
      });
      this.logger.info(
        { paymentId, currentStatus: payment.status },
        'completeStripePayment: payment already terminal — skipping duplicate transition',
      );
      return;
    }

    if (this.hasMismatchedStripeIntentId(payment, stripeIntentId)) {
      this.auditWarn('payment.webhook.transition_ignored', {
        transition: 'completed',
        orderId: payment.orderId,
        paymentId,
        stripeIntentId,
        expectedStripeIntentId: payment.stripePaymentIntentId,
        reason: 'stripe_intent_mismatch',
      });
      this.logger.warn(
        {
          paymentId,
          expectedStripeIntentId: payment.stripePaymentIntentId,
          receivedStripeIntentId: stripeIntentId,
        },
        'completeStripePayment: Stripe intent ID mismatch — skipping transition',
      );
      return;
    }

    const completedPayment = await this.completePaymentWithOutbox(
      paymentId,
      payment.orderId,
      payment.userId,
      payment.amount,
      payment.currency,
      stripeIntentId,
    );

    if (!completedPayment) {
      const currentPayment = await this.paymentsRepo.findById(paymentId);
      this.auditInfo('payment.webhook.transition_ignored', {
        transition: 'completed',
        orderId: payment.orderId,
        paymentId,
        stripeIntentId,
        reason: 'state_changed_concurrently',
        currentStatus: currentPayment?.status,
      });
      this.logger.info(
        { paymentId, currentStatus: currentPayment?.status },
        'completeStripePayment: payment state changed concurrently — skipping duplicate transition',
      );
      return;
    }

    this.auditInfo('payment.webhook.transition_applied', {
      transition: 'completed',
      orderId: payment.orderId,
      paymentId,
      stripeIntentId,
    });
  }

  // ── Private helpers ──────────────────────────────────────────────────────────

  /**
   * Create a mock payment as COMPLETED and write the outbox event atomically.
   * Used in local dev and test environments where Stripe is not available.
   */
  private async completeMockPayment(
    orderId: string,
    userId: string,
    amount: number,
    currency: string,
  ): Promise<Payment> {
    const stripeIntentId = `mock_pi_${orderId}`;

    let payment: Payment | undefined;

    await this.db.transaction(async (tx) => {
      const [inserted] = await tx
        .insert(payments)
        .values({
          orderId,
          userId,
          amount,
          currency,
          status: PAYMENT_STATUS.COMPLETED,
          stripePaymentIntentId: stripeIntentId,
        })
        .returning();
      payment = inserted;

      await tx.insert(outbox).values(
        buildOutboxRow('payments.payment.captured', orderId, {
          orderId,
          paymentId: inserted.id,
          userId,
          amount,
          currency,
        }),
      );
    });

    this.logger.info(
      { paymentId: payment!.id, orderId },
      'Payment completed (mock) — outbox entry written',
    );
    this.auditInfo('payment.charge.completed', {
      orderId,
      paymentId: payment!.id,
      userId,
      amount,
      currency,
      mode: 'mock',
      stripeIntentId,
    });
    return payment!;
  }

  private async readIntent(id: string): Promise<Stripe.PaymentIntent | null> {
    try {
      const intent = await this.stripe.paymentIntents.retrieve(id);
      if (intent.id === id && intent.status) return intent;
    } catch {
      this.logger.warn({ stripeIntentId: id }, 'Could not retrieve Stripe PaymentIntent');
    }
    return null;
  }

  private orderNotPayable(details: {
    orderId: string;
    userId: string;
    orderStatus: string;
    paymentId?: string;
  }): ConflictException {
    this.auditWarn('payment.charge.rejected', { ...details, reason: 'order_not_payable' });
    return new ConflictException({
      error: {
        code: 'ORDER_NOT_PAYABLE',
        message: 'Order is not payable in its current state',
      },
    });
  }

  /**
   * A pending payment whose order has closed gets no create or confirm. An earlier
   * attempt may still have taken the money: that completes, so the order's flow can
   * finish or refund it. Otherwise the buyer is told the order cannot be paid.
   */
  private async settleClosedOrderPayment(seen: Payment, orderStatus: string): Promise<Payment> {
    // Read again: another request may have stored an intent or finished the payment.
    const payment = (await this.paymentsRepo.findById(seen.id)) ?? seen;
    if (payment.status !== PAYMENT_STATUS.PENDING) return payment;

    if (payment.stripePaymentIntentId && !this.isMockMode) {
      const intent = await this.readIntent(payment.stripePaymentIntentId);
      if (intent?.status === 'succeeded') {
        return this.resolveStripeIntentOutcome(payment, intent);
      }
    }

    throw this.orderNotPayable({
      orderId: payment.orderId,
      userId: payment.userId,
      orderStatus,
      paymentId: payment.id,
    });
  }

  private async confirmPendingPayment(previous: Payment, token: string): Promise<Payment> {
    if (this.isMockMode) {
      return this.resolvePendingMockChargeOutcome(previous, token);
    }

    // An earlier create may have succeeded without returning its ID. After
    // key expiry even an identical retry could charge a second intent.
    if (
      !previous.stripePaymentIntentId &&
      Date.now() - previous.createdAt.getTime() >= CREATE_RETRY_WINDOW_MS
    ) {
      return previous;
    }

    const payment = await this.paymentsRepo.beginAttempt(previous);
    if (!payment) return (await this.paymentsRepo.findById(previous.id)) ?? previous;

    try {
      this.auditInfo('payment.charge.stripe_requested', {
        orderId: payment.orderId,
        paymentId: payment.id,
        attemptKind: payment.stripePaymentIntentId
          ? 'confirm_existing_intent'
          : 'create_and_confirm_intent',
      });

      const intent = payment.stripePaymentIntentId
        ? await this.stripe.paymentIntents.confirm(payment.stripePaymentIntentId, {
            payment_method: token,
          })
        : await this.stripe.paymentIntents.create(
            {
              amount: payment.amount,
              currency: payment.currency,
              payment_method: token,
              confirm: true,
              automatic_payment_methods: { enabled: true, allow_redirects: 'never' },
              metadata: {
                orderId: payment.orderId,
                userId: payment.userId,
                paymentId: payment.id,
              },
            },
            { idempotencyKey: payment.orderId },
          );

      return this.resolveStripeIntentOutcome(payment, intent);
    } catch (err) {
      const stripeError = err instanceof Stripe.errors.StripeError ? err : undefined;
      this.auditWarn('payment.charge.stripe_error', {
        orderId: payment.orderId,
        paymentId: payment.id,
        errorType: stripeError?.type,
        errorCode: stripeError?.code,
      });

      // A concurrent response may have bound the ID while create was in flight.
      const latest = payment.stripePaymentIntentId
        ? payment
        : await this.paymentsRepo.findById(payment.id);
      if (latest && TERMINAL_PAYMENT_STATUSES.has(latest.status)) return latest;
      const id = latest?.stripePaymentIntentId ?? stripeError?.payment_intent?.id;
      if (id) {
        const current = await this.readIntent(id);
        // A timeout can precede execution. A negative read then still
        // describes the previous attempt, not a rejection of this one.
        const rejected =
          err instanceof Stripe.errors.StripeCardError ||
          err instanceof Stripe.errors.StripeInvalidRequestError;
        if (current && (rejected || !FAILED_INTENT_STATUSES.has(current.status))) {
          return this.resolveStripeIntentOutcome(payment, current);
        }
        return this.paymentsRepo.updateStatus(
          payment.id,
          PAYMENT_STATUS.PENDING,
          id,
          payment.updatedAt,
        );
      }
      if (
        err instanceof Stripe.errors.StripeCardError &&
        err.code &&
        DEFINITE_CARD_ERRORS.has(err.code)
      ) {
        return this.recordStripeFailure(payment);
      }
      // No definitive outcome. A webhook may have settled during the request.
      return latest ?? payment;
    }
  }

  private async recordStripeFailure(
    payment: Payment,
    intent?: Pick<Stripe.PaymentIntent, 'id' | 'status'>,
  ): Promise<Payment> {
    const current = await this.paymentsRepo.updateStatus(
      payment.id,
      PAYMENT_STATUS.FAILED,
      intent?.id,
      payment.updatedAt,
    );
    if (current.status !== PAYMENT_STATUS.FAILED) return current;
    this.auditWarn('payment.charge.failed', {
      orderId: payment.orderId,
      paymentId: payment.id,
      userId: payment.userId,
      stripeIntentId: intent?.id,
      stripeStatus: intent?.status,
    });
    this.logger.warn(
      {
        paymentId: payment.id,
        orderId: payment.orderId,
        stripeIntentId: intent?.id,
        stripeStatus: intent?.status,
      },
      'Stripe PaymentIntent returned a terminal failure status',
    );
    throw new InternalServerErrorException({
      error: { code: 'PAYMENT_FAILED', message: 'Payment processing failed' },
    });
  }

  private async resolveStripeIntentOutcome(
    payment: Payment,
    intent: Pick<Stripe.PaymentIntent, 'id' | 'status'>,
  ): Promise<Payment> {
    if (FAILED_INTENT_STATUSES.has(intent.status)) {
      return this.recordStripeFailure(payment, intent);
    }

    if (intent.status !== 'succeeded') {
      const pendingPayment = await this.paymentsRepo.updateStatus(
        payment.id,
        PAYMENT_STATUS.PENDING,
        intent.id,
        payment.updatedAt,
      );
      this.auditInfo('payment.charge.pending', {
        orderId: payment.orderId,
        paymentId: payment.id,
        userId: payment.userId,
        stripeIntentId: intent.id,
        stripeStatus: intent.status,
      });
      this.logger.info(
        {
          paymentId: payment.id,
          orderId: payment.orderId,
          stripeIntentId: intent.id,
          stripeStatus: intent.status,
        },
        'Stripe PaymentIntent created without terminal success; awaiting webhook completion',
      );
      return pendingPayment;
    }

    const completedPayment = await this.completePaymentWithOutbox(
      payment.id,
      payment.orderId,
      payment.userId,
      payment.amount,
      payment.currency,
      intent.id,
    );

    if (!completedPayment) {
      const currentPayment = await this.paymentsRepo.findById(payment.id);
      if (currentPayment) {
        this.auditInfo('payment.charge.returned_existing', {
          orderId: currentPayment.orderId,
          paymentId: currentPayment.id,
          status: currentPayment.status,
        });
        return currentPayment;
      }

      throw new InternalServerErrorException({
        error: { code: 'PAYMENT_FAILED', message: 'Payment processing failed' },
      });
    }

    this.auditInfo('payment.charge.completed', {
      orderId: payment.orderId,
      paymentId: payment.id,
      userId: payment.userId,
      amount: payment.amount,
      currency: payment.currency,
      mode: this.isMockMode ? 'mock' : 'live',
      stripeIntentId: intent.id,
    });
    return completedPayment;
  }

  private async resolvePendingMockChargeOutcome(payment: Payment, token: string): Promise<Payment> {
    if (this.isMockDeclinedToken(token)) {
      return this.failPendingMockCharge(payment, MOCK_DECLINED_REASON);
    }

    const stripeIntentId = this.buildMockStripeIntentId(payment.orderId);
    const completedPayment = await this.completePaymentWithOutbox(
      payment.id,
      payment.orderId,
      payment.userId,
      payment.amount,
      payment.currency,
      stripeIntentId,
      false,
    );

    if (!completedPayment) {
      const currentPayment = await this.paymentsRepo.findById(payment.id);
      if (currentPayment) {
        this.auditInfo('payment.charge.returned_existing', {
          orderId: currentPayment.orderId,
          paymentId: currentPayment.id,
          status: currentPayment.status,
        });
        return currentPayment;
      }

      throw new InternalServerErrorException({
        error: { code: 'PAYMENT_FAILED', message: 'Payment processing failed' },
      });
    }

    this.auditInfo('payment.charge.completed', {
      orderId: payment.orderId,
      paymentId: payment.id,
      userId: payment.userId,
      amount: payment.amount,
      currency: payment.currency,
      mode: 'mock',
      stripeIntentId,
    });
    return completedPayment;
  }

  private async failPendingMockCharge(payment: Payment, reason: string): Promise<never> {
    const stripeIntentId = this.buildMockStripeIntentId(payment.orderId, 'failed');
    const failedPayment = await this.failPaymentWithOutbox(
      payment.id,
      payment.orderId,
      payment.userId,
      payment.amount,
      payment.currency,
      reason,
      stripeIntentId,
    );

    if (failedPayment) {
      this.auditWarn('payment.charge.failed', {
        orderId: payment.orderId,
        paymentId: payment.id,
        userId: payment.userId,
        amount: payment.amount,
        currency: payment.currency,
        mode: 'mock',
        stripeIntentId,
        reason,
      });
    }

    throw new InternalServerErrorException({
      error: { code: 'PAYMENT_FAILED', message: reason },
    });
  }

  private async failMockCharge(
    orderId: string,
    userId: string,
    amount: number,
    currency: string,
    reason: string,
  ): Promise<never> {
    let payment: Payment | undefined;
    const stripeIntentId = this.buildMockStripeIntentId(orderId, 'failed');

    await this.db.transaction(async (tx) => {
      const [inserted] = await tx
        .insert(payments)
        .values({
          orderId,
          userId,
          amount,
          currency,
          status: PAYMENT_STATUS.FAILED,
          stripePaymentIntentId: stripeIntentId,
        })
        .returning();
      payment = inserted;

      await tx.insert(outbox).values(
        buildOutboxRow('payments.payment.failed', orderId, {
          orderId,
          paymentId: inserted.id,
          userId,
          reason,
        }),
      );
    });

    this.auditWarn('payment.charge.failed', {
      orderId,
      paymentId: payment?.id,
      userId,
      amount,
      currency,
      mode: 'mock',
      stripeIntentId,
      reason,
    });
    this.logger.warn(
      { orderId, paymentId: payment?.id, reason },
      'Mock payment declined — outbox entry written',
    );

    throw new InternalServerErrorException({
      error: { code: 'PAYMENT_FAILED', message: reason },
    });
  }

  /**
   * Mark a payment as COMPLETED and write the outbox event in a single DB transaction.
   */
  private async completePaymentWithOutbox(
    paymentId: string,
    orderId: string,
    userId: string,
    amount: number,
    currency: string,
    stripeIntentId: string,
    live = true,
  ): Promise<Payment | null> {
    let updated: Payment | undefined;

    await this.db.transaction(async (tx) => {
      const [row] = await tx
        .update(payments)
        .set({
          status: PAYMENT_STATUS.COMPLETED,
          stripePaymentIntentId: stripeIntentId,
          updatedAt: new Date(),
        })
        .where(
          and(
            eq(payments.id, paymentId),
            live
              ? inArray(payments.status, [PAYMENT_STATUS.PENDING, PAYMENT_STATUS.FAILED])
              : eq(payments.status, PAYMENT_STATUS.PENDING),
            live ? matchesIntent(stripeIntentId) : undefined,
          ),
        )
        .returning();

      if (!row) {
        return;
      }

      updated = row;

      await tx.insert(outbox).values(
        buildOutboxRow('payments.payment.captured', orderId, {
          orderId,
          paymentId,
          userId,
          amount,
          currency,
        }),
      );
    });

    if (!updated) {
      return null;
    }

    this.logger.info({ paymentId, stripeIntentId }, 'Payment completed — outbox entry written');
    return updated;
  }

  private async failPaymentWithOutbox(
    paymentId: string,
    orderId: string,
    userId: string,
    amount: number,
    currency: string,
    reason: string,
    stripeIntentId: string,
  ): Promise<Payment | null> {
    let updated: Payment | undefined;

    await this.db.transaction(async (tx) => {
      const [row] = await tx
        .update(payments)
        .set({
          status: PAYMENT_STATUS.FAILED,
          stripePaymentIntentId: stripeIntentId,
          updatedAt: new Date(),
        })
        .where(and(eq(payments.id, paymentId), eq(payments.status, PAYMENT_STATUS.PENDING)))
        .returning();

      if (!row) {
        return;
      }

      updated = row;

      await tx.insert(outbox).values(
        buildOutboxRow('payments.payment.failed', orderId, {
          orderId,
          paymentId,
          userId,
          reason,
          amount,
          currency,
        }),
      );
    });

    if (!updated) {
      return null;
    }

    this.logger.warn({ paymentId, stripeIntentId }, 'Payment failed — outbox entry written');
    return updated;
  }

  private hasMismatchedStripeIntentId(
    payment: Pick<Payment, 'stripePaymentIntentId'>,
    stripeIntentId: string | undefined,
  ): boolean {
    if (!payment.stripePaymentIntentId || !stripeIntentId) {
      return false;
    }
    return payment.stripePaymentIntentId !== stripeIntentId;
  }
}
