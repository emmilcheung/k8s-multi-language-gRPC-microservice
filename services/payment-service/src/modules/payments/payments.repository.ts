import { Injectable, Inject } from '@nestjs/common';
import { and, desc, eq, isNull, or, sql } from 'drizzle-orm';
import { DRIZZLE_DB, type DrizzleDB } from '../../database/database.module';
import {
  paymentCustomers,
  payments,
  savedPaymentMethods,
  type NewPayment,
  type NewPaymentCustomer,
  type NewSavedPaymentMethod,
  type Payment,
  type PaymentCustomer,
  PAYMENT_STATUS,
  type SavedPaymentMethod,
} from '../../database/schema';

// Check the binding in the UPDATE itself. A webhook may have bound an intent
// since the caller read the row.
export function matchesIntent(id?: string) {
  return id
    ? or(isNull(payments.stripePaymentIntentId), eq(payments.stripePaymentIntentId, id))
    : undefined;
}

// pg returns JS Dates with millisecond precision, including for legacy rows.
export function sameAttempt(started: Date) {
  return sql`date_trunc('milliseconds', ${payments.updatedAt}) = ${started.toISOString()}::timestamptz`;
}

@Injectable()
export class PaymentsRepository {
  constructor(@Inject(DRIZZLE_DB) private readonly db: DrizzleDB) {}

  async findPaymentCustomerByUserId(userId: string): Promise<PaymentCustomer | null> {
    const [row] = await this.db
      .select()
      .from(paymentCustomers)
      .where(eq(paymentCustomers.userId, userId));
    return row ?? null;
  }

  async createPaymentCustomer(data: NewPaymentCustomer): Promise<PaymentCustomer> {
    const [row] = await this.db.insert(paymentCustomers).values(data).returning();
    return row;
  }

  async create(data: NewPayment): Promise<Payment> {
    const [row] = await this.db.insert(payments).values(data).returning();
    return row;
  }

  async findById(id: string): Promise<Payment | null> {
    const [row] = await this.db.select().from(payments).where(eq(payments.id, id));
    return row ?? null;
  }

  async findByOrderId(orderId: string): Promise<Payment | null> {
    const [row] = await this.db.select().from(payments).where(eq(payments.orderId, orderId));
    return row ?? null;
  }

  async findSavedPaymentMethodById(id: string): Promise<SavedPaymentMethod | null> {
    const [row] = await this.db
      .select()
      .from(savedPaymentMethods)
      .where(eq(savedPaymentMethods.id, id));
    return row ?? null;
  }

  async findSavedPaymentMethodByProviderId(
    providerPaymentMethodId: string,
  ): Promise<SavedPaymentMethod | null> {
    const [row] = await this.db
      .select()
      .from(savedPaymentMethods)
      .where(eq(savedPaymentMethods.providerPaymentMethodId, providerPaymentMethodId));
    return row ?? null;
  }

  async listSavedPaymentMethodsByUserId(userId: string): Promise<SavedPaymentMethod[]> {
    return this.db
      .select()
      .from(savedPaymentMethods)
      .where(and(eq(savedPaymentMethods.userId, userId), isNull(savedPaymentMethods.deletedAt)))
      .orderBy(desc(savedPaymentMethods.createdAt));
  }

  async createSavedPaymentMethod(data: NewSavedPaymentMethod): Promise<SavedPaymentMethod> {
    const [row] = await this.db.insert(savedPaymentMethods).values(data).returning();
    return row;
  }

  async setDefaultSavedPaymentMethod(
    userId: string,
    id: string,
  ): Promise<SavedPaymentMethod | null> {
    const now = new Date();

    return this.db.transaction(async (tx) => {
      await tx
        .update(savedPaymentMethods)
        .set({ isDefault: false, updatedAt: now })
        .where(and(eq(savedPaymentMethods.userId, userId), isNull(savedPaymentMethods.deletedAt)));

      const [row] = await tx
        .update(savedPaymentMethods)
        .set({ isDefault: true, updatedAt: now })
        .where(
          and(
            eq(savedPaymentMethods.userId, userId),
            eq(savedPaymentMethods.id, id),
            isNull(savedPaymentMethods.deletedAt),
          ),
        )
        .returning();

      return row ?? null;
    });
  }

  async softDeleteSavedPaymentMethod(
    userId: string,
    id: string,
  ): Promise<SavedPaymentMethod | null> {
    const [row] = await this.db
      .update(savedPaymentMethods)
      .set({
        isDefault: false,
        deletedAt: new Date(),
        updatedAt: new Date(),
      })
      .where(
        and(
          eq(savedPaymentMethods.userId, userId),
          eq(savedPaymentMethods.id, id),
          isNull(savedPaymentMethods.deletedAt),
        ),
      )
      .returning();

    return row ?? null;
  }

  async beginAttempt(payment: Payment): Promise<Payment | null> {
    // Even two writers in one millisecond must receive distinct versions.
    const [row] = await this.db
      .update(payments)
      .set({
        updatedAt: sql`greatest(date_trunc('milliseconds', clock_timestamp()),
        date_trunc('milliseconds', ${payments.updatedAt}) + interval '1 millisecond')`,
      })
      .where(
        and(
          eq(payments.id, payment.id),
          eq(payments.status, PAYMENT_STATUS.PENDING),
          payment.stripePaymentIntentId
            ? eq(payments.stripePaymentIntentId, payment.stripePaymentIntentId)
            : isNull(payments.stripePaymentIntentId),
        ),
      )
      .returning();
    return row ?? null;
  }

  async updateStatus(
    id: string,
    status: typeof PAYMENT_STATUS.PENDING | typeof PAYMENT_STATUS.FAILED,
    stripePaymentIntentId: string | undefined,
    started: Date,
  ): Promise<Payment> {
    const [row] = await this.db
      .update(payments)
      .set({
        status,
        ...(stripePaymentIntentId ? { stripePaymentIntentId } : {}),
        // Binding an ID must not erase a newer attempt marker.
        updatedAt: status === PAYMENT_STATUS.FAILED ? new Date() : undefined,
      })
      .where(
        and(
          eq(payments.id, id),
          eq(payments.status, PAYMENT_STATUS.PENDING),
          matchesIntent(stripePaymentIntentId),
          status === PAYMENT_STATUS.FAILED ? sameAttempt(started) : undefined,
        ),
      )
      .returning();
    if (row) return row;

    const current = await this.findById(id);
    if (!current) throw new Error('Payment disappeared during charge');
    return current;
  }
}
