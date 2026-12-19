Feature: Steps rapide cannot resolve

  Scenario: A step with no definition
    Given I am signed in
    When "Ada" pays for order "ord-1" with 2 coupons
    Then the order of "Ada" is pending with a total of 3600

  Scenario: The same missing step is reported once
    When "Ada" pays for order "ord-1" with 2 coupons

  Scenario: A step close to an existing one
    When "Ada" orders 1 "pen"
    Then the order of "Ada" is confirmed
