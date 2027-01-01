Feature: Access
  Scenario: Orders need a signed-in customer
    When I send a GET request to "/orders/ord-1"
    Then the response status is 401
