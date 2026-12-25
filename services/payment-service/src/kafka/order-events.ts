import { z } from 'zod';

/**
 * The fields this service reads from order-service events. Everything taken
 * from a record is logged or stored somewhere, so only values that pass these
 * schemas go past the consumer; unknown fields are dropped.
 */

/** Any UUID Postgres accepts in canonical form, whatever its version bits. */
const identifier = z.guid();

const CURRENCIES = new Set(Intl.supportedValuesOf('currency'));
/** `payments.amount` is a 32-bit integer column. */
const MAX_AMOUNT = 2_147_483_647;
/**
 * An ISO 8601 date-time on a real calendar date, with `Z` or an offset, as
 * Java's `OffsetDateTime.toString()` writes it. `Date.parse` alone also reads
 * loose text and rolls 30 February over into March.
 */
export const expiresAtSchema = z.iso.datetime({ offset: true });

export const orderCreatedSchema = z.object({
  data: z.object({
    orderId: identifier,
    userId: identifier,
    /**
     * order-service does not send one. An event without it is only observed:
     * the buyer pays through `POST /api/payments`.
     */
    amount: z.number().int().positive().max(MAX_AMOUNT).optional(),
    currency: z
      .string()
      // Upper-casing folds some non-ASCII letters into ASCII ones.
      .regex(/^[A-Za-z]{3}$/)
      .refine((code) => CURRENCIES.has(code.toUpperCase()))
      .nullish()
      .transform((code) => code ?? undefined),
    expiresAt: expiresAtSchema.optional(),
  }),
});

export const orderUnfulfillableSchema = z.object({
  data: z.object({
    orderId: identifier,
    /** A code such as ORDER_CANCELLED, never free text. */
    reason: z.string().regex(/^[A-Z][A-Z0-9_]{0,63}$/),
  }),
});
