// Copyright 2026 Rob Macrae. All rights reserved.
// SPDX-License-Identifier: LicenseRef-Proprietary
// REVISION: header-value-v1-unicode-names

import { afterEach, describe, expect, it } from "vitest";
import { encodeHeaderValue } from "./header-value";
import { getAuthHeaders, useAuthStore } from "@/stores/auth-store";

describe("encodeHeaderValue", () => {
  it("leaves plain ASCII unchanged", () => {
    expect(encodeHeaderValue("Bob O'Neil-Smith")).toBe("Bob O'Neil-Smith");
    expect(encodeHeaderValue("a+b@example.com")).toBe("a+b@example.com");
  });

  it.each(["引越ベンリーダ", "José", "Zoë 🐋", "100% Bob", "%E5", "a\r\nb"])(
    "round-trips %j as printable ASCII",
    (name) => {
      const encoded = encodeHeaderValue(name);
      expect(encoded).toMatch(/^[\x20-\x7e]*$/);
      expect(decodeURIComponent(encoded)).toBe(name);
    }
  );

  it("does not throw on a lone surrogate", () => {
    expect(decodeURIComponent(encodeHeaderValue("a\uD800b"))).toBe("a\uFFFDb");
  });
});

describe("getAuthHeaders", () => {
  afterEach(() => useAuthStore.setState({ user: null }));

  it("builds a valid request for a user with a Japanese name", () => {
    useAuthStore.setState({
      user: { id: "u1", email: "u@example.com", name: "引越ベンリーダ", createdAt: "" },
    });
    const request = new Request("http://localhost/", { headers: getAuthHeaders() });
    expect(decodeURIComponent(request.headers.get("X-User-Name")!)).toBe("引越ベンリーダ");
    expect(request.headers.get("X-User-Email")).toBe("u@example.com");
  });
});
