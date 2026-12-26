// app/auth/signup/page.tsx

import { AuthForm } from "@/components/auth-form";
import { AuthShell } from "@/components/auth/auth-shell";
import { signup } from "@/app/actions/auth";

export const metadata = { title: "Sign Up — Ticketing" };

interface Props {
  searchParams: Promise<{ next?: string }>;
}

export default async function SignupPage({ searchParams }: Props) {
  const { next } = await searchParams;

  return (
    <AuthShell>
      <AuthForm mode="signup" action={signup} next={next} />
    </AuthShell>
  );
}
