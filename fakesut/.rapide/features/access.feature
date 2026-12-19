Feature: Access

  Scenario: Orders need a signed-in customer
    When an anonymous visitor tries to order 1 "pen"
    Then the request is refused as unauthorized
