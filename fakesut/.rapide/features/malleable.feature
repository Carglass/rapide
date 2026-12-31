Feature: Malleable capabilities and recording proxies

  Background:
    Given I am signed in

  Scenario: A signed binary order receipt is decoded and verified
    When "Ada" orders 2 "book"
    Then the signed receipt of "Ada" verifies for a total of 2400

  Scenario: Order confirmation delivers a recorded outbound webhook
    When "Ada" orders 1 "pen"
    Then the order of "Ada" is eventually confirmed
    And an order confirmation webhook is delivered for "Ada"

  Scenario: A cancelled order emits no confirmation webhook
    Given "Ada" has ordered 1 "pen"
    When "Ada" cancels the order
    Then no confirmation webhook is delivered
