import {
  Resolver,
  ResolveField,
  Parent,
  Context,
  ResolveReference,
  Mutation,
  Args,
} from "@nestjs/graphql";
import { UseGuards, ForbiddenException } from "@nestjs/common";
import type { Request } from "express";
import { Logger } from "nestjs-pino";
import { toGraphQLError } from "../common/filters/global-exception.filter";
import { UserIdSignatureValidator } from "../common/security/user-id-signature.validator";
import { UserSettingsService } from "../modules/user-settings/user-settings.service";
import { UserLoader } from "./users.loader";
import {
  assertUserIdSignature,
  UserIdSigGuard,
} from "./guards/user-id-sig.guard";
import {
  UpdateBillingAddressDto,
  UpdatePreferencesDto,
  UpdateProfileDto,
} from "../modules/user-settings/user-settings.dto";

interface GqlContext {
  req: Request;
}

function requireUserId(ctx: GqlContext): string {
  const userId = ctx.req.headers["x-user-id"];
  if (typeof userId !== "string" || userId.length === 0) {
    throw new ForbiddenException("Missing X-User-Id");
  }
  return userId;
}

// Nest runs neither guards nor the exception filter for reference and field
// resolvers, so each one goes through here.
async function checkedLookup<T>(
  signatureValidator: UserIdSignatureValidator,
  logger: Logger,
  ctx: GqlContext,
  lookup: () => Promise<T>,
): Promise<T> {
  try {
    assertUserIdSignature(signatureValidator, ctx.req.headers);
    return await lookup();
  } catch (exception) {
    throw toGraphQLError(exception, logger);
  }
}

@Resolver("User")
export class UserResolver {
  constructor(
    private readonly userSettingsService: UserSettingsService,
    private readonly userLoader: UserLoader,
    private readonly signatureValidator: UserIdSignatureValidator,
    private readonly logger: Logger,
  ) {}

  private checked<T>(ctx: GqlContext, lookup: () => Promise<T>): Promise<T> {
    return checkedLookup(this.signatureValidator, this.logger, ctx, lookup);
  }

  // The user's own data, null for anyone else's.
  private ownData<T>(
    user: { id: string },
    ctx: GqlContext,
    load: (userId: string) => Promise<T>,
  ): Promise<T | null> {
    return this.checked(ctx, async () =>
      ctx.req.headers["x-user-id"] === user.id ? load(user.id) : null,
    );
  }

  // No parameter decorators: with one, Nest stops passing the reference.
  @ResolveReference()
  resolveReference(
    reference: { __typename: string; id: string },
    ctx: GqlContext,
  ): Promise<{ id: string }> {
    return this.checked(ctx, () => this.userLoader.load(reference.id));
  }

  @ResolveField()
  profile(@Parent() user: { id: string }, @Context() ctx: GqlContext) {
    return this.ownData(user, ctx, (id) =>
      this.userSettingsService.getProfile(id),
    );
  }

  @ResolveField()
  preferences(@Parent() user: { id: string }, @Context() ctx: GqlContext) {
    return this.ownData(user, ctx, (id) =>
      this.userSettingsService.getPreferences(id),
    );
  }

  @ResolveField()
  billingAddress(@Parent() user: { id: string }, @Context() ctx: GqlContext) {
    return this.ownData(user, ctx, (id) =>
      this.userSettingsService.getBillingAddress(id),
    );
  }
}

@Resolver()
export class UserSettingsMutationResolver {
  constructor(private readonly userSettingsService: UserSettingsService) {}

  @Mutation("updateProfile")
  @UseGuards(UserIdSigGuard)
  updateProfile(
    @Args("input") input: UpdateProfileDto,
    @Context() ctx: GqlContext,
  ) {
    return this.userSettingsService.updateProfile(requireUserId(ctx), input);
  }

  @Mutation("updatePreferences")
  @UseGuards(UserIdSigGuard)
  updatePreferences(
    @Args("input") input: UpdatePreferencesDto,
    @Context() ctx: GqlContext,
  ) {
    return this.userSettingsService.updatePreferences(
      requireUserId(ctx),
      input,
    );
  }

  @Mutation("updateBillingAddress")
  @UseGuards(UserIdSigGuard)
  updateBillingAddress(
    @Args("input") input: UpdateBillingAddressDto,
    @Context() ctx: GqlContext,
  ) {
    return this.userSettingsService.updateBillingAddress(
      requireUserId(ctx),
      input,
    );
  }
}

// Resolves UserProfile.billingAddress so existing `user.profile.billingAddress`
// selections continue to work alongside the new `user.billingAddress` field.
@Resolver("UserProfile")
export class UserProfileResolver {
  constructor(
    private readonly userSettingsService: UserSettingsService,
    private readonly signatureValidator: UserIdSignatureValidator,
    private readonly logger: Logger,
  ) {}

  @ResolveField()
  billingAddress(@Context() ctx: GqlContext) {
    return checkedLookup(
      this.signatureValidator,
      this.logger,
      ctx,
      async () => {
        const userId = ctx.req.headers["x-user-id"];
        if (typeof userId !== "string" || userId.length === 0) return null;
        return this.userSettingsService.getBillingAddress(userId);
      },
    );
  }
}
