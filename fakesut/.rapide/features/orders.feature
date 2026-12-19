Feature: Orders

  Background:
    Given I am signed in

  Scenario: A new order is pending with its total
    When "Ada" orders 3 "book"
    Then the order of "Ada" is pending with a total of 3600

  Scenario: An order is confirmed shortly after it is placed
    When "Ada" orders 1 "pen"
    Then the order of "Ada" is eventually confirmed

  Scenario: A cancelled order cannot be cancelled again
    Given "Ada" has ordered 1 "pen"
    When "Ada" cancels the order
    Then cancelling the order of "Ada" again is refused with "order already cancelled"

  Scenario: Orders are listed per customer
    Given "Ada" has ordered 1 "pen"
    And "Ada" has ordered 2 "book"
    And "Grace" has ordered 1 "book"
    Then "Ada" has 2 orders
    And "Grace" has 1 order

  Scenario Outline: Invalid orders are rejected
    When "Ada" orders <qty> "<sku>"
    Then the order is rejected with "<error>"

    Examples:
      | qty | sku  | error                |
      | 0   | pen  | qty must be positive |
      | 1   | lamp | unknown sku: lamp    |
